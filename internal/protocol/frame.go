// SPDX-License-Identifier: Apache-2.0
package protocol

import (
	"encoding/binary"
	"fmt"
)

const (
	// RFVFMagic is the 4-byte magic prefix for RayFlock Video/Viewport Frames.
	RFVFMagic        = "RFVF"
	RFVFVersion uint8 = 0x01
	RFVFHeaderSize   = 36

	// Frame payload codecs.
	FrameCodecWebPSDR8      uint8 = 0x01
	FrameCodecRGBA8Raw      uint8 = 0x02
	FrameCodecRGBA16FZstd   uint8 = 0x03
	FrameCodecPNGSDR8       uint8 = 0x04

	// Frame header flag bitmask.
	FrameFlagFinal           uint8 = 1 << 0
	FrameFlagDenoised        uint8 = 1 << 1
	FrameFlagHasAlpha        uint8 = 1 << 2
	FrameFlagDisplayReferred uint8 = 1 << 3

	// MaxFramePayloadBytes bounds decoded binary frame payloads to prevent OOM DoS (64 MiB).
	MaxFramePayloadBytes = 64 * 1024 * 1024
)

// BinaryFrameHeader is the fixed 36-byte big-endian RFVF header.
type BinaryFrameHeader struct {
	Version       uint8
	Codec         uint8
	Flags         uint8
	Reserved      uint8
	Epoch         uint32
	Rev           uint64
	SamplesDone   uint32
	SamplesTarget uint32
	Width         uint16
	Height        uint16
	ElapsedMS     uint32
}

// BinaryFrame pairs a decoded 36-byte RFVF header with its payload slice.
type BinaryFrame struct {
	Header  BinaryFrameHeader
	Payload []byte
}

// EncodeBinaryFrame serializes an RFVF header and payload into a contiguous byte slice.
func EncodeBinaryFrame(h BinaryFrameHeader, payload []byte) ([]byte, error) {
	if h.Version == 0 {
		h.Version = RFVFVersion
	}
	if h.Version != RFVFVersion {
		return nil, fmt.Errorf("%w: unsupported version %d", ErrInvalidFrame, h.Version)
	}
	if !isValidFrameCodec(h.Codec) {
		return nil, fmt.Errorf("%w: unknown frame codec 0x%02x", ErrInvalidFrame, h.Codec)
	}
	if len(payload) > MaxFramePayloadBytes {
		return nil, fmt.Errorf("%w: payload exceeds %d bytes", ErrInvalidFrame, MaxFramePayloadBytes)
	}
	buf := make([]byte, RFVFHeaderSize+len(payload))
	copy(buf[0:4], RFVFMagic)
	buf[4] = h.Version
	buf[5] = h.Codec
	buf[6] = h.Flags
	buf[7] = h.Reserved
	binary.BigEndian.PutUint32(buf[8:12], h.Epoch)
	binary.BigEndian.PutUint64(buf[12:20], h.Rev)
	binary.BigEndian.PutUint32(buf[20:24], h.SamplesDone)
	binary.BigEndian.PutUint32(buf[24:28], h.SamplesTarget)
	binary.BigEndian.PutUint16(buf[28:30], h.Width)
	binary.BigEndian.PutUint16(buf[30:32], h.Height)
	binary.BigEndian.PutUint32(buf[32:36], h.ElapsedMS)
	copy(buf[RFVFHeaderSize:], payload)
	return buf, nil
}

// DecodeBinaryFrame parses and validates a 36-byte big-endian RFVF binary frame.
func DecodeBinaryFrame(raw []byte) (BinaryFrame, error) {
	if len(raw) < RFVFHeaderSize {
		return BinaryFrame{}, fmt.Errorf("%w: short frame (%d < %d)", ErrInvalidFrame, len(raw), RFVFHeaderSize)
	}
	if string(raw[0:4]) != RFVFMagic {
		return BinaryFrame{}, fmt.Errorf("%w: bad magic %q", ErrInvalidFrame, raw[0:4])
	}
	ver := raw[4]
	if ver != RFVFVersion {
		return BinaryFrame{}, fmt.Errorf("%w: unsupported version %d", ErrInvalidFrame, ver)
	}
	codec := raw[5]
	if !isValidFrameCodec(codec) {
		return BinaryFrame{}, fmt.Errorf("%w: unsupported codec 0x%02x", ErrInvalidFrame, codec)
	}
	payloadLen := len(raw) - RFVFHeaderSize
	if payloadLen > MaxFramePayloadBytes {
		return BinaryFrame{}, fmt.Errorf("%w: payload too large (%d)", ErrInvalidFrame, payloadLen)
	}
	h := BinaryFrameHeader{
		Version:       ver,
		Codec:         codec,
		Flags:         raw[6],
		Reserved:      raw[7],
		Epoch:         binary.BigEndian.Uint32(raw[8:12]),
		Rev:           binary.BigEndian.Uint64(raw[12:20]),
		SamplesDone:   binary.BigEndian.Uint32(raw[20:24]),
		SamplesTarget: binary.BigEndian.Uint32(raw[24:28]),
		Width:         binary.BigEndian.Uint16(raw[28:30]),
		Height:        binary.BigEndian.Uint16(raw[30:32]),
		ElapsedMS:     binary.BigEndian.Uint32(raw[32:36]),
	}
	payload := make([]byte, payloadLen)
	copy(payload, raw[RFVFHeaderSize:])
	return BinaryFrame{Header: h, Payload: payload}, nil
}

// PeekFrameRevision extracts (epoch, rev) from a raw RFVF frame without copying payload.
func PeekFrameRevision(raw []byte) (epoch uint32, rev uint64, err error) {
	if len(raw) < RFVFHeaderSize || string(raw[0:4]) != RFVFMagic || raw[4] != RFVFVersion {
		return 0, 0, ErrInvalidFrame
	}
	return binary.BigEndian.Uint32(raw[8:12]), binary.BigEndian.Uint64(raw[12:20]), nil
}

func isValidFrameCodec(c uint8) bool {
	return c == FrameCodecWebPSDR8 || c == FrameCodecRGBA8Raw || c == FrameCodecRGBA16FZstd || c == FrameCodecPNGSDR8
}
