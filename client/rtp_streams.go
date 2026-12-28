// SPDX-License-Identifier: MIT

package main

// The RTP shape of each packet: its header fields, its padding and, once the
// server can read them, header extensions and a second stream. Ported from
// rtp_streams.go in SpaceNeuroX/proxy-turn-vk-android, which its server shares,
// so a change here has to match a change there.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"log"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	extOfferPackets     = 10
	extTimestampLimit   = uint32(1 << 31)
	obfsPadPayloadLimit = 1000
	obfsAudioPT         = 111
	obfsVideoPT         = 96
	obfsAudioMaxWire    = 300
	obfsAudioMinWire    = 100
	obfsAudioPadSpread  = 50
	obfsVideoMarkerOdds = 8
	obfsOpusFrameTicks  = 960
	obfsMaxFrameRun     = 1 << 16

	// More than any packet pads: a voice packet is padded up to at most this.
	obfsPadMax = obfsAudioMinWire + obfsAudioPadSpread

	obfsRandChunk = 4096

	rtpHeaderLenFull   = 24
	rtpHeaderLenLegacy = 12
)

// Returned once a clock-driven timestamp would wrap and so repeat a nonce; the
// session ends and its replacement starts a new clock.
var errObfsRekey = errors.New("obfs: RTP timestamp exhausted, reconnect required")

type rtpVideoStream struct {
	ssrc    uint32
	initSeq uint16
	base    uint32
	count   uint64
	start   time.Time
	last    int64
}

// ObfsState is one direction of one session: its sequence numbers and
// timestamps, and what the server has shown it can read.
type ObfsState struct {
	mu       sync.Mutex
	initSeq  uint16
	initTs   uint32
	count    uint64
	offer    int
	ext      bool
	extBase  uint32
	extStart time.Time
	extLast  int64
	frameRun int
	lastTs   uint32
	twcc     uint16
	marks    int
	dual     bool
	video    rtpVideoStream

	// Padding randomness, drawn ahead. Reading crypto/rand directly for it
	// cost two calls on every packet, measured at 2.1 of the 7.6 microseconds
	// it took to wrap one. It still comes from crypto/rand rather than a
	// cheap PRNG: the padding length is the part of this an observer sees
	// directly, and a predictable run of lengths is a fingerprint of its own.
	randBuf [obfsRandChunk]byte
	randPos int
}

func NewObfsState() *ObfsState {
	var buf [14]byte
	rand.Read(buf[:])
	initTs := binary.BigEndian.Uint32(buf[2:6])
	return &ObfsState{
		initSeq: binary.BigEndian.Uint16(buf[0:2]),
		initTs:  initTs,
		lastTs:  initTs,
		twcc:    binary.BigEndian.Uint16(buf[6:8]),
		video: rtpVideoStream{
			initSeq: binary.BigEndian.Uint16(buf[8:10]),
			base:    binary.BigEndian.Uint32(buf[10:14]),
		},
		randPos: obfsRandChunk, // empty, so the first packet fills it
	}
}

// Called with mu held, which the sequence counter already takes on every
// packet, so this adds no locking of its own.
func (s *ObfsState) fillRandom(dst []byte) {
	if s.randPos+len(dst) > len(s.randBuf) {
		rand.Read(s.randBuf[:])
		s.randPos = 0
	}
	s.randPos += copy(dst, s.randBuf[s.randPos:])
}

// OfferExtension sets the marker bit on the next packets, which a server that
// reads header extensions answers with them. A server that does not ignores it.
func (s *ObfsState) OfferExtension() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ext {
		s.offer = extOfferPackets
	}
}

// EnableExtension switches to the 24-byte header and to timestamps from the
// media clock, and reports whether this call made the switch.
func (s *ObfsState) EnableExtension() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ext {
		return false
	}
	s.ext = true
	s.offer = 0
	s.extBase = s.lastTs + 1
	s.extStart = time.Now()
	s.extLast = -1
	return true
}

// EnableDual sends large packets as a video stream of their own. Its SSRC is
// derived from the key, which is how the server pairs it with this one; the
// marks on the next voice packets tell the server to answer the same way.
func (s *ObfsState) EnableDual(key []byte, ssrc uint32) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dual || !s.ext {
		return false
	}
	s.dual = true
	s.marks = extOfferPackets
	s.video.ssrc = obfsPartnerSSRC(key, ssrc)
	s.video.start = time.Now()
	s.video.last = -1
	return true
}

// follow takes up what a packet from the server shows it can read: header
// extensions once it sends them, and two streams once it also marks them.
func (s *ObfsState) follow(wire []byte, cfg *ObfsConfig, key []byte, who string) {
	if !obfsHasExtension(wire) {
		return
	}
	if s.EnableExtension() {
		log.Printf("%s RTP: the server reads header extensions, sending them", who)
	}
	if cfg.Unified && obfsPeerAcceptsDual(wire) && s.EnableDual(key, cfg.SSRC) {
		log.Printf("%s RTP: audio and video go as separate streams", who)
	}
}

type rtpFields struct {
	ssrc   uint32
	pt     uint8
	seq    uint16
	ts     uint32
	marker bool
	ext    bool
	dual   bool
	video  bool
	abs    uint32
	twcc   uint16
}

// Called with mu held.
func (s *ObfsState) next(cfg *ObfsConfig, payloadLen int) (rtpFields, error) {
	if s.dual && rtpHeaderLenFull+payloadLen+chacha20poly1305.Overhead > obfsAudioMaxWire {
		return s.nextVideo()
	}
	pt := cfg.PayloadType
	if s.dual {
		pt = obfsAudioPT
	}
	c := s.count
	s.count++
	f := rtpFields{ssrc: cfg.SSRC, pt: pt, seq: s.initSeq + uint16(c), dual: s.dual}
	if !s.ext {
		f.ts = s.initTs + uint32(c)*960 + uint32(c>>16)
		s.lastTs = f.ts
		if s.offer > 0 {
			s.offer--
			f.marker = true
		}
		return f, nil
	}
	progress := int64(rtpTicks(time.Since(s.extStart), pt))
	if pt == obfsAudioPT {
		// Whole 20 ms Opus frames. More packets in one frame than there are
		// sequence numbers would repeat a nonce, so a full run moves it on.
		progress -= progress % obfsOpusFrameTicks
		if progress < s.extLast {
			progress = s.extLast
		}
		if progress == s.extLast && s.frameRun >= obfsMaxFrameRun {
			progress += obfsOpusFrameTicks
		}
	} else if progress <= s.extLast {
		progress = s.extLast + 1
	}
	if progress >= int64(extTimestampLimit) {
		return f, errObfsRekey
	}
	if progress == s.extLast {
		s.frameRun++
	} else {
		s.frameRun = 1
	}
	s.extLast = progress
	f.ts = s.extBase + uint32(progress)
	s.lastTs = f.ts
	if s.marks > 0 {
		s.marks--
		f.marker = true
	}
	s.stamp(&f)
	return f, nil
}

func (s *ObfsState) nextVideo() (rtpFields, error) {
	v := &s.video
	c := v.count
	v.count++
	f := rtpFields{ssrc: v.ssrc, pt: obfsVideoPT, seq: v.initSeq + uint16(c), dual: true, video: true}
	progress := int64(rtpTicks(time.Since(v.start), obfsVideoPT))
	if progress <= v.last {
		progress = v.last + 1
	}
	if progress >= int64(extTimestampLimit) {
		return f, errObfsRekey
	}
	v.last = progress
	f.ts = v.base + uint32(progress)
	s.stamp(&f)
	return f, nil
}

func (s *ObfsState) stamp(f *rtpFields) {
	f.ext = true
	f.abs = absSendTime(time.Now())
	f.twcc = s.twcc
	s.twcc++
}

// shape returns how much padding the packet ends with, its length byte
// included, and draws all but that byte into pad. Padding goes on small packets
// only, where a real call's sizes vary. Called with mu held.
func (s *ObfsState) shape(cfg *ObfsConfig, f *rtpFields, payloadLen int, pad *[obfsPadMax]byte) int {
	if !f.dual && (cfg.PaddingMax <= 0 || payloadLen >= obfsPadPayloadLimit) {
		return 0
	}
	var rnd [2]byte
	s.fillRandom(rnd[:])
	n := 0
	switch {
	case !f.dual:
		n = int(rnd[0]) % (cfg.PaddingMax + 1)
	case f.video:
		f.marker = rnd[0]%obfsVideoMarkerOdds == 0
	default:
		if wire := rtpHeaderLenFull + payloadLen + chacha20poly1305.Overhead; wire < obfsAudioMinWire {
			n = obfsAudioMinWire + int(rnd[1])%(obfsAudioPadSpread+1) - wire
		}
	}
	if n > 1 {
		s.fillRandom(pad[:n-1])
	}
	return n
}

func rtpTicks(elapsed time.Duration, payloadType uint8) uint64 {
	rate := uint64(48000)
	if payloadType == obfsVideoPT {
		rate = 90000
	}
	secs := uint64(elapsed / time.Second)
	nanos := uint64(elapsed % time.Second)
	return secs*rate + nanos*rate/uint64(time.Second)
}

func absSendTime(t time.Time) uint32 {
	frac := uint64(t.Nanosecond()) << 18 / uint64(time.Second)
	return uint32(uint64(t.Unix())<<18|frac) & 0xffffff
}

// obfsBuildNonce builds the 12-byte AEAD nonce from the RTP fields:
// [SSRC 4B][SeqNum 2B][0x00 0x00][Timestamp 4B].
func obfsBuildNonce(ssrc uint32, seq uint16, ts uint32) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint32(n[0:4], ssrc)
	binary.BigEndian.PutUint16(n[4:6], seq)
	binary.BigEndian.PutUint32(n[8:12], ts)
	return n
}

// putRTPHeader writes the 12-byte header, and with f.ext the RFC 8285
// one-byte-header extension real WebRTC sends: abs-send-time and
// transport-wide-cc, padded to 24 bytes.
func putRTPHeader(out []byte, f rtpFields, padded bool) {
	out[0] = 0x80
	if padded {
		out[0] |= 0x20
	}
	out[1] = f.pt & 0x7F
	if f.marker {
		out[1] |= 0x80
	}
	binary.BigEndian.PutUint16(out[2:4], f.seq)
	binary.BigEndian.PutUint32(out[4:8], f.ts)
	binary.BigEndian.PutUint32(out[8:12], f.ssrc)
	if !f.ext {
		return
	}
	out[0] |= 0x10
	out[12], out[13], out[14], out[15] = 0xbe, 0xde, 0x00, 0x02
	out[16] = 0x32
	out[17], out[18], out[19] = byte(f.abs>>16), byte(f.abs>>8), byte(f.abs)
	out[20] = 0x51
	binary.BigEndian.PutUint16(out[21:23], f.twcc)
	out[23] = 0
}

func rtpHeaderLength(wire []byte) (int, error) {
	if wire[0]&0x10 == 0 {
		return rtpHeaderLenLegacy, nil
	}
	if len(wire) < rtpHeaderLenLegacy+4 {
		return 0, errors.New("obfs: packet too short for declared extension")
	}
	return rtpHeaderLenLegacy + 4 + 4*int(binary.BigEndian.Uint16(wire[14:16])), nil
}

func obfsHasExtension(wire []byte) bool {
	return len(wire) > 0 && wire[0]&0x10 != 0
}

func obfsPeerAcceptsDual(wire []byte) bool {
	return len(wire) > 1 && wire[0]&0x10 != 0 && wire[1]&0x80 != 0
}

func obfsPartnerSSRC(key []byte, ssrc uint32) uint32 {
	mac := hmac.New(sha256.New, key)
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], ssrc)
	mac.Write([]byte("rtp-video-ssrc"))
	mac.Write(b[:])
	partner := binary.BigEndian.Uint32(mac.Sum(nil))
	if partner == ssrc {
		partner ^= 1
	}
	return partner
}
