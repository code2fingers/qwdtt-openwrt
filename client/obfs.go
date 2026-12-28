// SPDX-License-Identifier: MIT
// obfs.go - WebRTC SRTP-like obfuscation for DTLS traffic
// Each UDP packet is wrapped in an RTP header making it indistinguishable
// from a real WebRTC call to DPI systems.
//
// Packet format:
//   [RTP Header 12 or 24 bytes][ChaCha20-Poly1305 payload+tag][Padding 0-N bytes][PadLen 1 byte]
//
// The RTP header fields (SSRC + SeqNum + Timestamp) form the 12-byte AEAD
// nonce, so no separate nonce prefix is needed. The header is the AEAD's
// associated data. rtp_streams.go decides what goes in it.

package main

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/chacha20poly1305"
)

// ─── Configuration ───

// ObfsConfig holds per-session obfuscation parameters.
type ObfsConfig struct {
	SSRC        uint32 // Synchronization Source - random per session
	PayloadType uint8  // RTP payload type (111 = OPUS dynamic)
	PaddingMax  int    // Max random padding bytes appended
	Unified     bool   // Large packets go as a separate video stream once the server agrees
}

// NewObfsConfig creates a config with random SSRC and sane defaults.
// mode: "audio" (OPUS-like, PT 111), "video" (H264-like, PT 96) or "unified"
// (audio until the server agrees to voice and video).
func NewObfsConfig(mode string) *ObfsConfig {
	var buf [4]byte
	rand.Read(buf[:])

	pt := uint8(obfsAudioPT)
	pad := 24
	mode = normalizeObfsMode(mode)
	if mode == "video" {
		pt = obfsVideoPT
		pad = 60
	}

	return &ObfsConfig{
		SSRC:        binary.BigEndian.Uint32(buf[:]),
		PayloadType: pt,
		PaddingMax:  pad,
		Unified:     mode == "unified",
	}
}

func normalizeObfsMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "video":
		return "video"
	case "unified":
		return "unified"
	}
	return "audio"
}

// ─── Wrap (encrypt + add RTP header) ───

// obfsWrapPacket wraps a plaintext payload into an RTP-like packet with authenticated encryption.
func obfsWrapPacket(aead cipher.AEAD, payload []byte, cfg *ObfsConfig, state *ObfsState) ([]byte, error) {
	if len(payload) == 0 {
		return nil, errors.New("obfs: empty payload")
	}

	var pad [obfsPadMax]byte
	state.mu.Lock()
	f, err := state.next(cfg, len(payload))
	padTotal := 0
	if err == nil {
		padTotal = state.shape(cfg, &f, len(payload), &pad)
	}
	state.mu.Unlock()
	if err != nil {
		return nil, err
	}

	headerLen := rtpHeaderLenLegacy
	if f.ext {
		headerLen = rtpHeaderLenFull
	}
	outLen := headerLen + len(payload) + chacha20poly1305.Overhead + padTotal
	out := make([]byte, outLen)
	putRTPHeader(out, f, padTotal > 0)

	nonce := obfsBuildNonce(f.ssrc, f.seq, f.ts)
	sealed := aead.Seal(out[headerLen:headerLen], nonce, payload, out[:headerLen])

	if padTotal > 0 {
		copy(out[headerLen+len(sealed):], pad[:padTotal-1])
		// Last byte = total padding count (RFC 3550 §5.1)
		out[outLen-1] = byte(padTotal)
	}

	return out, nil
}

// ─── Unwrap (strip RTP header + decrypt) ───

// obfsUnwrapPacket strips the RTP header+extension, removes padding, and
// decrypts the payload. Returns number of plaintext bytes written to dst.
func obfsUnwrapPacket(aead cipher.AEAD, wire, dst []byte) (int, error) {
	if len(wire) < rtpHeaderLenLegacy+1 { // minimum: bare 12-byte header + at least 1 byte
		return 0, errors.New("obfs: packet too short")
	}

	// Validate RTP version
	if (wire[0] >> 6) != 2 {
		return 0, errors.New("obfs: not RTP v2")
	}

	headerLen, err := rtpHeaderLength(wire)
	if err != nil {
		return 0, err
	}
	if len(wire) < headerLen+1 {
		return 0, errors.New("obfs: packet too short for declared extension")
	}

	// Extract RTP fields for nonce
	seq := binary.BigEndian.Uint16(wire[2:4])
	ts := binary.BigEndian.Uint32(wire[4:8])
	ssrc := binary.BigEndian.Uint32(wire[8:12])

	// Handle padding (P bit)
	payloadEnd := len(wire)
	if wire[0]&0x20 != 0 {
		padLen := int(wire[len(wire)-1])
		if padLen == 0 || padLen > payloadEnd-headerLen {
			return 0, fmt.Errorf("obfs: invalid padding length %d", padLen)
		}
		payloadEnd -= padLen
	}

	ciphertextLen := payloadEnd - headerLen
	if ciphertextLen <= chacha20poly1305.Overhead {
		return 0, errors.New("obfs: no payload after stripping header/padding")
	}
	if ciphertextLen-chacha20poly1305.Overhead > len(dst) {
		return 0, errors.New("obfs: dst buffer too small")
	}

	nonce := obfsBuildNonce(ssrc, seq, ts)
	plain, err := aead.Open(dst[:0], nonce, wire[headerLen:payloadEnd], wire[:headerLen])
	if err != nil {
		return 0, fmt.Errorf("obfs: auth: %w", err)
	}

	return len(plain), nil
}

// ─── Detection ───

// obfsIsRTPPacket checks if a raw UDP packet looks like our obfuscated RTP.
// Used by the server and client to reject non-obfuscated packets.
func obfsIsRTPPacket(wire []byte) bool {
	if len(wire) < rtpHeaderLenLegacy+1 {
		return false
	}
	// RTP version must be 2
	if (wire[0] >> 6) != 2 {
		return false
	}
	// Our payload types: 111 (audio) or 96 (video)
	pt := wire[1] & 0x7F
	return pt == obfsAudioPT || pt == obfsVideoPT
}
