// SPDX-License-Identifier: Apache-2.0
package protocol

import (
	"encoding/binary"
	"fmt"
	"math"
)

var RFVTMagic = [4]byte{'R', 'F', 'V', 'T'}

const (
	// RFVFMagic is the 4-byte magic prefix for RayFlock Video/Viewport Frames.
	RFVFMagic            = "RFVF"
	RFVFVersion    uint8 = 0x01
	RFVFHeaderSize       = 36
	RFVTHeaderSize       = 52

	// Frame payload codecs.
	FrameCodecWebPSDR8    uint8 = 0x01
	FrameCodecRGBA8Raw    uint8 = 0x02
	FrameCodecRGBA16FZstd uint8 = 0x03
	FrameCodecPNGSDR8     uint8 = 0x04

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

// TileFrameHeader extends the common viewport header with the cropped tile bounds.
type TileFrameHeader struct {
	BinaryFrameHeader
	TileID, TotalTiles uint16
	TileX, TileY       uint16
	CanvasW, CanvasH   uint16
	WorkerSlot         uint8
}

func (h TileFrameHeader) Region() TileRegion {
	return TileRegion{
		TileID: int(h.TileID), TotalTiles: int(h.TotalTiles), WorkerSlot: int(h.WorkerSlot),
		X: int(h.TileX), Y: int(h.TileY), Width: int(h.Width), Height: int(h.Height),
		CanvasW: int(h.CanvasW), CanvasH: int(h.CanvasH),
	}
}

func (t TileRegion) Valid() bool {
	return t.TileID >= 0 && t.TileID < t.TotalTiles && t.TotalTiles <= math.MaxUint16 &&
		t.WorkerSlot >= 0 && t.WorkerSlot <= math.MaxUint8 &&
		t.CanvasW > 0 && t.CanvasW <= math.MaxUint16 && t.CanvasH > 0 && t.CanvasH <= math.MaxUint16 &&
		t.X >= 0 && t.Width > 0 && t.Width <= t.CanvasW-t.X &&
		t.Y >= 0 && t.Height > 0 && t.Height <= t.CanvasH-t.Y && t.OverscanPx >= 0
}

// BinaryFrame pairs a decoded 36-byte RFVF header with its payload slice.
type BinaryFrame struct {
	Header  BinaryFrameHeader
	Payload []byte
}

// EncodeBinaryFrame serializes an RFVF header and payload into a contiguous byte slice.
func EncodeBinaryFrame(h BinaryFrameHeader, payload []byte) ([]byte, error) {
	return encodeFrame(h, payload, RFVFMagic, RFVFHeaderSize)
}

func encodeFrame(h BinaryFrameHeader, payload []byte, magic string, headerSize int) ([]byte, error) {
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
	buf := make([]byte, headerSize+len(payload))
	copy(buf[0:4], magic)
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
	copy(buf[headerSize:], payload)
	return buf, nil
}

func EncodeTileFrame(h TileFrameHeader, payload []byte) ([]byte, error) {
	if h.Reserved != 0 || !h.Region().Valid() {
		return nil, ErrInvalidFrame
	}
	buf, err := encodeFrame(h.BinaryFrameHeader, payload, string(RFVTMagic[:]), RFVTHeaderSize)
	if err != nil {
		return nil, err
	}
	binary.BigEndian.PutUint16(buf[36:38], h.TileID)
	binary.BigEndian.PutUint16(buf[38:40], h.TotalTiles)
	binary.BigEndian.PutUint16(buf[40:42], h.TileX)
	binary.BigEndian.PutUint16(buf[42:44], h.TileY)
	binary.BigEndian.PutUint16(buf[44:46], h.CanvasW)
	binary.BigEndian.PutUint16(buf[46:48], h.CanvasH)
	buf[48] = h.WorkerSlot
	return buf, nil
}

// DecodeBinaryFrame parses and validates a 36-byte big-endian RFVF binary frame.
func DecodeBinaryFrame(raw []byte) (BinaryFrame, error) {
	h, err := decodeHeader(raw, RFVFMagic, RFVFHeaderSize)
	if err != nil {
		return BinaryFrame{}, err
	}
	payload := make([]byte, len(raw)-RFVFHeaderSize)
	copy(payload, raw[RFVFHeaderSize:])
	return BinaryFrame{Header: h, Payload: payload}, nil
}

func decodeHeader(raw []byte, magic string, headerSize int) (BinaryFrameHeader, error) {
	if len(raw) < headerSize {
		return BinaryFrameHeader{}, fmt.Errorf("%w: short frame (%d < %d)", ErrInvalidFrame, len(raw), headerSize)
	}
	if string(raw[0:4]) != magic {
		return BinaryFrameHeader{}, fmt.Errorf("%w: bad magic %q", ErrInvalidFrame, raw[0:4])
	}
	ver := raw[4]
	if ver != RFVFVersion {
		return BinaryFrameHeader{}, fmt.Errorf("%w: unsupported version %d", ErrInvalidFrame, ver)
	}
	codec := raw[5]
	if !isValidFrameCodec(codec) {
		return BinaryFrameHeader{}, fmt.Errorf("%w: unsupported codec 0x%02x", ErrInvalidFrame, codec)
	}
	payloadLen := len(raw) - headerSize
	if payloadLen > MaxFramePayloadBytes {
		return BinaryFrameHeader{}, fmt.Errorf("%w: payload too large (%d)", ErrInvalidFrame, payloadLen)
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
	return h, nil
}

func DecodeTileFrameHeader(raw []byte) (TileFrameHeader, error) {
	base, err := decodeHeader(raw, string(RFVTMagic[:]), RFVTHeaderSize)
	if err != nil {
		return TileFrameHeader{}, err
	}
	h := TileFrameHeader{
		BinaryFrameHeader: base,
		TileID:            binary.BigEndian.Uint16(raw[36:38]),
		TotalTiles:        binary.BigEndian.Uint16(raw[38:40]),
		TileX:             binary.BigEndian.Uint16(raw[40:42]),
		TileY:             binary.BigEndian.Uint16(raw[42:44]),
		CanvasW:           binary.BigEndian.Uint16(raw[44:46]),
		CanvasH:           binary.BigEndian.Uint16(raw[46:48]),
		WorkerSlot:        raw[48],
	}
	if h.Reserved != 0 || raw[49]|raw[50]|raw[51] != 0 || !h.Region().Valid() {
		return TileFrameHeader{}, ErrInvalidFrame
	}
	return h, nil
}

func IsTileFrame(raw []byte) bool {
	return len(raw) >= RFVTHeaderSize && [4]byte(raw[:4]) == RFVTMagic
}

// PeekFrameRevision extracts (epoch, rev) without copying either frame's payload.
func PeekFrameRevision(raw []byte) (epoch uint32, rev uint64, err error) {
	if len(raw) < RFVFHeaderSize || raw[4] != RFVFVersion || (string(raw[:4]) != RFVFMagic && !IsTileFrame(raw)) {
		return 0, 0, ErrInvalidFrame
	}
	return binary.BigEndian.Uint32(raw[8:12]), binary.BigEndian.Uint64(raw[12:20]), nil
}

func isValidFrameCodec(c uint8) bool {
	return c == FrameCodecWebPSDR8 || c == FrameCodecRGBA8Raw || c == FrameCodecRGBA16FZstd || c == FrameCodecPNGSDR8
}
