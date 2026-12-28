package main

// Ported from obfs_test.go in SpaceNeuroX/proxy-turn-vk-android v1.5.1.

import (
	"bytes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// What a server before v1.5.1 reads: a fixed 12-byte header, whatever the X
// bit says. Our own unwrap follows the X bit and would hide a packet such a
// server cannot read.
func oldServerUnwrap(aead cipher.AEAD, wire, dst []byte) (int, error) {
	const rtpHeaderLen = 12
	if len(wire) < rtpHeaderLen+1 {
		return 0, errors.New("obfs: packet too short")
	}
	if (wire[0] >> 6) != 2 {
		return 0, errors.New("obfs: not RTP v2")
	}
	seq := binary.BigEndian.Uint16(wire[2:4])
	ts := binary.BigEndian.Uint32(wire[4:8])
	ssrc := binary.BigEndian.Uint32(wire[8:12])
	payloadEnd := len(wire)
	if wire[0]&0x20 != 0 {
		padLen := int(wire[len(wire)-1])
		if padLen == 0 || padLen > payloadEnd-rtpHeaderLen {
			return 0, fmt.Errorf("obfs: invalid padding length %d", padLen)
		}
		payloadEnd -= padLen
	}
	ciphertextLen := payloadEnd - rtpHeaderLen
	if ciphertextLen <= chacha20poly1305.Overhead {
		return 0, errors.New("obfs: no payload")
	}
	if ciphertextLen-chacha20poly1305.Overhead > len(dst) {
		return 0, errors.New("obfs: dst buffer too small")
	}
	plain, err := aead.Open(dst[:0], obfsBuildNonce(ssrc, seq, ts), wire[rtpHeaderLen:payloadEnd], wire[:rtpHeaderLen])
	if err != nil {
		return 0, err
	}
	return len(plain), nil
}

func testObfs(t *testing.T, mode string) ([]byte, cipher.AEAD, *ObfsConfig, *ObfsState) {
	t.Helper()
	key, aead := testKey(t, "obfs-test-password")
	return key, aead, NewObfsConfig(mode), NewObfsState()
}

func mustWrap(t *testing.T, aead cipher.AEAD, payload []byte, cfg *ObfsConfig, st *ObfsState) []byte {
	t.Helper()
	wire, err := obfsWrapPacket(aead, payload, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

// A v1.5.1 server marks its first extension packets, offering two streams to
// a client that wants them.
func announcingServerState() *ObfsState {
	st := NewObfsState()
	st.EnableExtension()
	st.marks = extOfferPackets
	return st
}

func TestObfsOfferMarksFirstPacketsOnly(t *testing.T) {
	_, aead, cfg, st := testObfs(t, "audio")
	st.OfferExtension()
	plain := make([]byte, 64)
	for i := 0; i < extOfferPackets+5; i++ {
		wire := mustWrap(t, aead, []byte("hello"), cfg, st)
		if wire[0]&0x10 != 0 {
			t.Fatalf("packet %d has extension before server agreed", i)
		}
		if got, want := wire[1]&0x80 != 0, i < extOfferPackets; got != want {
			t.Fatalf("packet %d marker=%v, want %v", i, got, want)
		}
		if wire[1]&0x7f != obfsAudioPT {
			t.Fatalf("payload type %d", wire[1]&0x7f)
		}
		m, err := obfsUnwrapPacket(aead, wire, plain)
		if err != nil || string(plain[:m]) != "hello" {
			t.Fatalf("new unwrap: %v %q", err, plain[:m])
		}
	}
}

func TestObfsPaddingOnlyOnSmallPackets(t *testing.T) {
	const turnAndIPv4 = 4 + 28
	for _, tc := range []struct {
		mode   string
		inner  int
		maxIP  int
		maxPad int
	}{
		{"audio", 1280, 1352, 24},
		{"video", 1280, 1352, 60},
		{"audio", 1358, 1430, 24},
		{"video", 1358, 1430, 60},
	} {
		_, aead, cfg, st := testObfs(t, tc.mode)
		st.EnableExtension()
		plain := make([]byte, 2048)
		padded, unpadded := 0, 0
		for i := 0; i < 2000; i++ {
			size := 1 + i*tc.inner/2000
			if i == 1999 {
				size = tc.inner
			}
			payload := bytes.Repeat([]byte{byte(i)}, size)
			wire := mustWrap(t, aead, payload, cfg, st)
			pad := len(wire) - rtpHeaderLenFull - size - chacha20poly1305.Overhead
			if (wire[0]&0x20 != 0) != (pad > 0) {
				t.Fatalf("%s size %d: P bit %v with %d padding bytes", tc.mode, size, wire[0]&0x20 != 0, pad)
			}
			if pad > tc.maxPad || (size >= obfsPadPayloadLimit && pad != 0) {
				t.Fatalf("%s size %d: %d padding bytes", tc.mode, size, pad)
			}
			if pad > 0 {
				padded++
			} else if size < obfsPadPayloadLimit {
				unpadded++
			}
			if ip := len(wire) + turnAndIPv4; ip > tc.maxIP {
				t.Fatalf("%s size %d: IP packet %d > %d", tc.mode, size, ip, tc.maxIP)
			}
			m, err := obfsUnwrapPacket(aead, wire, plain)
			if err != nil || !bytes.Equal(plain[:m], payload) {
				t.Fatalf("%s size %d: unwrap %v", tc.mode, size, err)
			}
		}
		if padded == 0 || unpadded == 0 {
			t.Fatalf("%s: padded=%d unpadded=%d", tc.mode, padded, unpadded)
		}
	}
}

func TestObfsUnpaddedLegacyPacketsReadByOldServer(t *testing.T) {
	_, aead, cfg, st := testObfs(t, "video")
	plain := make([]byte, 2048)
	for _, size := range []int{1, 100, 999, 1000, 1300} {
		payload := bytes.Repeat([]byte{0x5a}, size)
		wire := mustWrap(t, aead, payload, cfg, st)
		m, err := oldServerUnwrap(aead, wire, plain)
		if err != nil || !bytes.Equal(plain[:m], payload) {
			t.Fatalf("size %d: old server %v", size, err)
		}
	}
}

func TestObfsExtensionHeaderLayout(t *testing.T) {
	for _, mode := range []string{"audio", "video"} {
		_, aead, cfg, st := testObfs(t, mode)
		mustWrap(t, aead, []byte("legacy"), cfg, st)
		st.EnableExtension()
		plain := make([]byte, 64)
		var prevTwcc uint16
		for i := 0; i < 3; i++ {
			before := absSendTime(time.Now())
			wire := mustWrap(t, aead, []byte("extended"), cfg, st)
			after := absSendTime(time.Now())
			if wire[0]&^0x20 != 0x90 {
				t.Fatalf("%s: first byte %#x, want V=2 X=1", mode, wire[0])
			}
			if wire[1]&0x80 != 0 || wire[1]&0x7f != cfg.PayloadType {
				t.Fatalf("%s: second byte %#x", mode, wire[1])
			}
			if !bytes.Equal(wire[12:16], []byte{0xbe, 0xde, 0x00, 0x02}) || wire[16] != 0x32 || wire[20] != 0x51 || wire[23] != 0 {
				t.Fatalf("%s: extension block % x", mode, wire[12:24])
			}
			twcc := binary.BigEndian.Uint16(wire[21:23])
			if i > 0 && twcc != prevTwcc+1 {
				t.Fatalf("%s: transport-cc %d after %d", mode, twcc, prevTwcc)
			}
			prevTwcc = twcc
			abs := uint32(wire[17])<<16 | uint32(wire[18])<<8 | uint32(wire[19])
			if (abs-before)&0xffffff > (after-before)&0xffffff {
				t.Fatalf("%s: abs-send-time %#x outside the wrap's %#x..%#x", mode, abs, before, after)
			}
			m, err := obfsUnwrapPacket(aead, wire, plain)
			if err != nil || string(plain[:m]) != "extended" {
				t.Fatalf("%s: unwrap %v %q", mode, err, plain[:m])
			}
			if _, err := oldServerUnwrap(aead, wire, plain); err == nil {
				t.Fatalf("%s: old server must not be sent extension packets", mode)
			}
		}
	}
}

func TestObfsExtensionTimestampsFollowClock(t *testing.T) {
	for _, tc := range []struct {
		mode string
		rate float64
	}{{"audio", 48000}, {"video", 90000}} {
		_, aead, cfg, st := testObfs(t, tc.mode)
		var lastLegacy uint32
		for i := 0; i < 50; i++ {
			wire := mustWrap(t, aead, []byte("x"), cfg, st)
			lastLegacy = binary.BigEndian.Uint32(wire[4:8])
		}
		st.EnableExtension()
		first := mustWrap(t, aead, []byte("x"), cfg, st)
		start := time.Now()
		ts0 := binary.BigEndian.Uint32(first[4:8])
		if int32(ts0-lastLegacy) <= 0 {
			t.Fatalf("%s: timestamp went back on switch: %d -> %d", tc.mode, lastLegacy, ts0)
		}
		prev := ts0
		for i := 0; i < 2000; i++ {
			wire := mustWrap(t, aead, []byte("x"), cfg, st)
			ts := binary.BigEndian.Uint32(wire[4:8])
			if tc.mode == "audio" {
				if int32(ts-prev) < 0 || (ts-ts0)%obfsOpusFrameTicks != 0 {
					t.Fatalf("audio: timestamp %d after %d is not on an Opus frame from %d", ts, prev, ts0)
				}
			} else if int32(ts-prev) <= 0 {
				t.Fatalf("%s: timestamp not increasing in burst: %d -> %d", tc.mode, prev, ts)
			}
			prev = ts
		}
		time.Sleep(200 * time.Millisecond)
		wire := mustWrap(t, aead, []byte("x"), cfg, st)
		elapsed := time.Since(start).Seconds()
		ts := binary.BigEndian.Uint32(wire[4:8])
		got := float64(ts - ts0)
		want := tc.rate * elapsed
		if got < want*0.9-obfsOpusFrameTicks || got > tc.rate*(elapsed+0.2) {
			t.Fatalf("%s: timestamp advanced %v ticks over ~%.3fs, want about %v", tc.mode, got, elapsed, want)
		}
	}
}

func TestObfsExtensionNoncesNeverRepeat(t *testing.T) {
	_, aead, cfg, st := testObfs(t, "audio")
	st.EnableExtension()
	seen := map[string]bool{}
	for i := 0; i < 200000; i++ {
		wire := mustWrap(t, aead, []byte("n"), cfg, st)
		n := string(obfsBuildNonce(cfg.SSRC, binary.BigEndian.Uint16(wire[2:4]), binary.BigEndian.Uint32(wire[4:8])))
		if seen[n] {
			t.Fatalf("nonce repeated at packet %d", i)
		}
		seen[n] = true
	}
}

func TestObfsExtensionStopsBeforeTimestampWrap(t *testing.T) {
	_, aead, cfg, st := testObfs(t, "audio")
	st.EnableExtension()
	st.mu.Lock()
	st.extStart = time.Now().Add(-time.Duration(extTimestampLimit/48000+1) * time.Second)
	st.mu.Unlock()
	if _, err := obfsWrapPacket(aead, []byte("x"), cfg, st); !errors.Is(err, errObfsRekey) {
		t.Fatalf("err = %v, want errObfsRekey", err)
	}
}

func TestObfsUnwrapAcceptsLongerExtensionBlock(t *testing.T) {
	_, aead, cfg, st := testObfs(t, "audio")
	st.mu.Lock()
	f, err := st.next(cfg, 12)
	st.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	header := make([]byte, 20)
	header[0] = 0x90
	header[1] = cfg.PayloadType
	binary.BigEndian.PutUint16(header[2:4], f.seq)
	binary.BigEndian.PutUint32(header[4:8], f.ts)
	binary.BigEndian.PutUint32(header[8:12], cfg.SSRC)
	copy(header[12:], []byte{0xbe, 0xde, 0x00, 0x01, 0x10, 0xaa, 0x00, 0x00})
	wire := aead.Seal(header, obfsBuildNonce(cfg.SSRC, f.seq, f.ts), []byte("one-word-ext"), header)
	plain := make([]byte, 64)
	m, err := obfsUnwrapPacket(aead, wire, plain)
	if err != nil || string(plain[:m]) != "one-word-ext" {
		t.Fatalf("unwrap: %v %q", err, plain[:m])
	}
}

func newUDPPair(t *testing.T) (*net.UDPConn, *net.UDPConn) {
	t.Helper()
	a, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	b, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

func testDirectConn(t *testing.T, mode string) (*obfsDirectConn, *net.UDPConn, *net.UDPConn) {
	t.Helper()
	key, aead, cfg, st := testObfs(t, mode)
	st.OfferExtension()
	relay, server := newUDPPair(t)
	return &obfsDirectConn{relay: relay, peer: server.LocalAddr(), aead: aead, key: key, cfg: cfg, writeState: st}, relay, server
}

func serverReply(t *testing.T, conn *obfsDirectConn, relay, server *net.UDPConn, st *ObfsState) {
	t.Helper()
	if _, err := server.WriteTo(mustWrap(t, conn.aead, []byte("welcome"), NewObfsConfig("audio"), st), relay.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	_ = relay.SetReadDeadline(time.Now().Add(2 * time.Second))
	plain := make([]byte, 1600)
	m, err := conn.Read(plain)
	if err != nil || string(plain[:m]) != "welcome" {
		t.Fatalf("read: %v %q", err, plain[:m])
	}
}

func readFromClient(t *testing.T, server *net.UDPConn) []byte {
	t.Helper()
	buf := make([]byte, 2048)
	_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := server.ReadFrom(buf)
	if err != nil {
		t.Fatal(err)
	}
	return buf[:n]
}

func TestDirectConnSwitchesToExtensionWhenServerAnswersWithIt(t *testing.T) {
	conn, relay, server := testDirectConn(t, "audio")
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if first := readFromClient(t, server); first[0]&0x10 != 0 || first[1]&0x80 == 0 {
		t.Fatalf("first packet must be legacy with marker, got % x", first[:2])
	}
	srvSt := NewObfsState()
	srvSt.EnableExtension()
	serverReply(t, conn, relay, server, srvSt)
	if _, err := conn.Write([]byte("after")); err != nil {
		t.Fatal(err)
	}
	if after := readFromClient(t, server); after[0]&0x10 == 0 || after[1]&0x80 != 0 {
		t.Fatalf("client did not switch to extension format: % x", after[:2])
	}
}

func TestDirectConnStaysLegacyWithOldServer(t *testing.T) {
	for _, mode := range []string{"audio", "unified"} {
		conn, relay, server := testDirectConn(t, mode)
		srvSt := NewObfsState()
		plain := make([]byte, 1600)
		for i := 0; i < 30; i++ {
			payload := bytes.Repeat([]byte{byte(i)}, 1+i*43)
			if _, err := conn.Write(payload); err != nil {
				t.Fatal(err)
			}
			wire := readFromClient(t, server)
			if wire[0]&0x10 != 0 {
				t.Fatalf("%s: packet %d sent with extension to an old server", mode, i)
			}
			if m, err := oldServerUnwrap(conn.aead, wire, plain); err != nil || !bytes.Equal(plain[:m], payload) {
				t.Fatalf("%s: old server cannot read packet %d: %v", mode, i, err)
			}
			serverReply(t, conn, relay, server, srvSt)
		}
		if conn.writeState.ext || conn.writeState.dual {
			t.Fatalf("%s: switched without server support", mode)
		}
	}
}

// Packets written by the v1.5.1 server under the password below, which is all
// this side can check of the two agreeing.
var serverFixtures = map[string]string{
	"legacy": "a06f269022eff0ba0cde95d5f5744f1bcc80857a9721a7005a0f7d3a5f92ff83212052f93e7ebd5040178afef2f7b65335fbc5e58d674f2406c60d",
	"ext":    "b06f69b1e3c4f2d72bc61e43bede0002325133a05175eb005cf36054b9e49f4d50d4ae8ed813186085cc767234e9aa0ced60d0889ddef343127193c0b761de9ca4f9e4a4280f",
}

func TestObfsCrossModuleFixtures(t *testing.T) {
	_, aead := testKey(t, "cross-module-password")
	plain := make([]byte, 256)
	for name, hexWire := range serverFixtures {
		wire, err := hex.DecodeString(hexWire)
		if err != nil {
			t.Fatal(err)
		}
		m, err := obfsUnwrapPacket(aead, wire, plain)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(plain[:m]) != "from-server:"+name {
			t.Fatalf("%s: payload %q", name, plain[:m])
		}
	}
}

func TestObfsPartnerSSRC(t *testing.T) {
	key, _ := testKey(t, "obfs-test-password")
	otherKey, _ := testKey(t, "another-password")
	const ssrc = 0x12345678
	partner := obfsPartnerSSRC(key, ssrc)
	if partner == ssrc || partner != obfsPartnerSSRC(key, ssrc) {
		t.Fatalf("partner %08x for %08x", partner, ssrc)
	}
	if obfsPartnerSSRC(otherKey, ssrc) == partner {
		t.Fatal("partner SSRC does not depend on the key")
	}
}

func TestObfsDualStreamLayout(t *testing.T) {
	key, aead, cfg, st := testObfs(t, "unified")
	if !cfg.Unified || cfg.PayloadType != obfsAudioPT {
		t.Fatalf("unified config %+v", cfg)
	}
	if st.EnableDual(key, cfg.SSRC) {
		t.Fatal("dual streams enabled before the extension")
	}
	st.EnableExtension()
	if !st.EnableDual(key, cfg.SSRC) {
		t.Fatal("dual streams not enabled")
	}
	videoSSRC := obfsPartnerSSRC(key, cfg.SSRC)
	plain := make([]byte, 2048)
	nonces := map[string]bool{}
	lastTs := map[uint32]uint32{}
	lastSeq := map[uint32]uint16{}
	var lastTwcc uint16
	audio, video, markers := 0, 0, 0
	for i := 0; i < 6000; i++ {
		size := 1 + (i*7919)%1280
		payload := bytes.Repeat([]byte{byte(i)}, size)
		wire := mustWrap(t, aead, payload, cfg, st)
		ssrc := binary.BigEndian.Uint32(wire[8:12])
		seq := binary.BigEndian.Uint16(wire[2:4])
		ts := binary.BigEndian.Uint32(wire[4:8])
		pt := wire[1] & 0x7f
		pad := len(wire) - rtpHeaderLenFull - size - chacha20poly1305.Overhead
		base := rtpHeaderLenFull + size + chacha20poly1305.Overhead
		if wire[0]&0x10 == 0 {
			t.Fatalf("packet %d without extension", i)
		}
		if (wire[0]&0x20 != 0) != (pad > 0) {
			t.Fatalf("packet %d: P bit with %d padding bytes", i, pad)
		}
		switch {
		case base > obfsAudioMaxWire:
			video++
			if ssrc != videoSSRC || pt != obfsVideoPT || pad != 0 {
				t.Fatalf("large packet %d: ssrc %08x pt %d pad %d", i, ssrc, pt, pad)
			}
			if wire[1]&0x80 != 0 {
				markers++
			}
		default:
			audio++
			if ssrc != cfg.SSRC || pt != obfsAudioPT || (wire[1]&0x80 != 0) != (audio <= extOfferPackets) {
				t.Fatalf("small packet %d: ssrc %08x pt %d marker %v", i, ssrc, pt, wire[1]&0x80 != 0)
			}
			if base < obfsAudioMinWire {
				if len(wire) < obfsAudioMinWire || len(wire) > obfsAudioMinWire+obfsAudioPadSpread {
					t.Fatalf("tiny packet %d padded to %d", i, len(wire))
				}
			} else if pad != 0 {
				t.Fatalf("audio packet %d of %d bytes padded", i, base)
			}
		}
		if prev, ok := lastTs[ssrc]; ok {
			if int32(ts-prev) < 0 || (ssrc == videoSSRC && ts == prev) || seq != lastSeq[ssrc]+1 {
				t.Fatalf("packet %d: stream %08x ts %d->%d seq %d->%d", i, ssrc, prev, ts, lastSeq[ssrc], seq)
			}
		}
		lastTs[ssrc], lastSeq[ssrc] = ts, seq
		twcc := binary.BigEndian.Uint16(wire[21:23])
		if i > 0 && twcc != lastTwcc+1 {
			t.Fatalf("packet %d: transport-cc %d after %d", i, twcc, lastTwcc)
		}
		lastTwcc = twcc
		n := string(obfsBuildNonce(ssrc, seq, ts))
		if nonces[n] {
			t.Fatalf("nonce repeated at packet %d", i)
		}
		nonces[n] = true
		m, err := obfsUnwrapPacket(aead, wire, plain)
		if err != nil || !bytes.Equal(plain[:m], payload) {
			t.Fatalf("packet %d: unwrap %v", i, err)
		}
	}
	if audio == 0 || video == 0 || markers == 0 || markers > video/3 {
		t.Fatalf("audio=%d video=%d markers=%d", audio, video, markers)
	}
}

func TestUnifiedClientSplitsStreamsOnlyWhenServerAnnounces(t *testing.T) {
	for _, tc := range []struct {
		name   string
		server func() *ObfsState
		ext    bool
		dual   bool
	}{
		{"released server", NewObfsState, false, false},
		{"extension-only server", func() *ObfsState { st := NewObfsState(); st.EnableExtension(); return st }, true, false},
		{"dual-stream server", announcingServerState, true, true},
	} {
		conn, relay, server := testDirectConn(t, "unified")
		serverReply(t, conn, relay, server, tc.server())
		if got := conn.writeState.dual; got != tc.dual {
			t.Fatalf("%s: dual=%v, want %v", tc.name, got, tc.dual)
		}
		plain := make([]byte, 2048)
		ssrcs := map[uint32]bool{}
		for i := 0; i < 40; i++ {
			payload := bytes.Repeat([]byte{byte(i)}, 1+i*31)
			if _, err := conn.Write(payload); err != nil {
				t.Fatal(err)
			}
			wire := readFromClient(t, server)
			ssrcs[binary.BigEndian.Uint32(wire[8:12])] = true
			if tc.ext && wire[0]&0x10 == 0 {
				t.Fatalf("%s: packet %d sent without extension", tc.name, i)
			}
			if !tc.ext {
				if wire[0]&0x10 != 0 {
					t.Fatalf("%s: extension sent to a released server", tc.name)
				}
				m, err := oldServerUnwrap(conn.aead, wire, plain)
				if err != nil || !bytes.Equal(plain[:m], payload) {
					t.Fatalf("%s: released server cannot read packet %d: %v", tc.name, i, err)
				}
			}
		}
		if want := map[bool]int{false: 1, true: 2}[tc.dual]; len(ssrcs) != want {
			t.Fatalf("%s: client used %d SSRCs, want %d", tc.name, len(ssrcs), want)
		}
	}
}

func TestAudioClientIgnoresDualAnnouncement(t *testing.T) {
	conn, relay, server := testDirectConn(t, "audio")
	serverReply(t, conn, relay, server, announcingServerState())
	if st := conn.writeState; !st.ext || st.dual {
		t.Fatalf("ext=%v dual=%v", st.ext, st.dual)
	}
}

func TestObfsAudioTimestampsFollowOpusFrames(t *testing.T) {
	_, aead, cfg, st := testObfs(t, "audio")
	st.EnableExtension()
	wholeFrames := func(d time.Duration) uint32 {
		ticks := uint32(d * 48000 / time.Second)
		return ticks - ticks%obfsOpusFrameTicks
	}
	const ago = 150 * time.Millisecond
	start := time.Now().Add(-ago)
	st.mu.Lock()
	st.extStart = start
	st.mu.Unlock()
	wire := mustWrap(t, aead, []byte("x"), cfg, st)
	elapsed := time.Since(start)
	got := binary.BigEndian.Uint32(wire[4:8]) - st.extBase
	if got%obfsOpusFrameTicks != 0 || got < wholeFrames(ago) || got > wholeFrames(elapsed) {
		t.Fatalf("timestamp %d ticks after %v, want a whole frame from %d to %d", got, elapsed, wholeFrames(ago), wholeFrames(elapsed))
	}
}

func TestObfsAudioFrameRunIsCapped(t *testing.T) {
	_, aead, cfg, st := testObfs(t, "audio")
	st.EnableExtension()
	st.mu.Lock()
	st.extLast = 1000 * obfsOpusFrameTicks
	st.frameRun = obfsMaxFrameRun - 2
	st.mu.Unlock()
	ts := func() uint32 {
		return binary.BigEndian.Uint32(mustWrap(t, aead, []byte("x"), cfg, st)[4:8])
	}
	first := ts()
	if second := ts(); second != first {
		t.Fatalf("frame changed before the run was full: %d -> %d", first, second)
	}
	if third := ts(); third-first != obfsOpusFrameTicks {
		t.Fatalf("frame after a full run moved by %d", third-first)
	}
	if fourth := ts(); fourth != first+obfsOpusFrameTicks {
		t.Fatalf("new frame did not start a new run: %d", fourth-first)
	}
}
