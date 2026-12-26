# SPDX-License-Identifier: Apache-2.0
"""36-byte big-endian RFVF binary frame encoder/decoder and monotonic revision guard.

Wire layout (strictly byte-for-byte identical to Go internal/protocol/frame.go):
  0..3   4s  Magic "RFVF"
  4      B   Version (uint8, 0x01)
  5      B   Codec (0x01=WebP_SDR8, 0x02=RGBA8_RAW, 0x03=RGBA16F_ZSTD, 0x04=PNG_SDR8)
  6      B   Flags (bit0=Final, bit1=Denoised, bit2=HasAlpha, bit3=DisplayReferred)
  7      B   Reserved (uint8, 0x00)
  8..11  I   Epoch (uint32)
  12..19 Q   Rev (uint64)
  20..23 I   SamplesDone (uint32)
  24..27 I   SamplesTarget (uint32)
  28..29 H   Width (uint16)
  30..31 H   Height (uint16)
  32..35 I   ElapsedMS (uint32)
  36..N      Payload bytes (bounded by MAX_FRAME_PAYLOAD_BYTES = 64 MiB)
"""

from __future__ import annotations

from dataclasses import dataclass
import struct
from typing import Tuple, Union

RFVF_MAGIC: bytes = b"RFVF"
RFVT_MAGIC: bytes = b"RFVT"
RFVF_VERSION: int = 0x01
RFVF_HEADER_SIZE: int = 36
RFVT_HEADER_SIZE: int = 52

FRAME_CODEC_WEBP_SDR8: int = 0x01
FRAME_CODEC_RGBA8_RAW: int = 0x02
FRAME_CODEC_RGBA16F_ZSTD: int = 0x03
FRAME_CODEC_PNG_SDR8: int = 0x04

VALID_FRAME_CODECS = frozenset(
    {
        FRAME_CODEC_WEBP_SDR8,
        FRAME_CODEC_RGBA8_RAW,
        FRAME_CODEC_RGBA16F_ZSTD,
        FRAME_CODEC_PNG_SDR8,
    }
)

FRAME_FLAG_FINAL: int = 1 << 0
FRAME_FLAG_DENOISED: int = 1 << 1
FRAME_FLAG_HAS_ALPHA: int = 1 << 2
FRAME_FLAG_DISPLAY_REFERRED: int = 1 << 3

MAX_PAYLOAD = MAX_FRAME_PAYLOAD_BYTES = 64 << 20

_HEADER_STRUCT = struct.Struct(">4sBBBBIQIIHHI")
_TILE_TAIL_STRUCT = struct.Struct(">HHHHHHBBBB")
_REV_STRUCT = struct.Struct(">IQ")

assert _HEADER_STRUCT.size == RFVF_HEADER_SIZE
assert _HEADER_STRUCT.size + _TILE_TAIL_STRUCT.size == RFVT_HEADER_SIZE


class RFVFError(ValueError):
    """Raised when encoding or decoding an invalid RFVF binary frame."""


@dataclass(frozen=True)
class RFVFHeader:
    """Fixed 36-byte big-endian RFVF binary frame header."""

    codec: int
    epoch: int
    rev: int
    samples_done: int
    samples_target: int
    width: int
    height: int
    elapsed_ms: int
    flags: int = 0
    version: int = RFVF_VERSION
    reserved: int = 0

    @property
    def is_final(self) -> bool:
        return bool(self.flags & FRAME_FLAG_FINAL)

    @property
    def is_denoised(self) -> bool:
        return bool(self.flags & FRAME_FLAG_DENOISED)

    @property
    def has_alpha(self) -> bool:
        return bool(self.flags & FRAME_FLAG_HAS_ALPHA)

    @property
    def is_display_referred(self) -> bool:
        return bool(self.flags & FRAME_FLAG_DISPLAY_REFERRED)


@dataclass(frozen=True)
class RFVFFrame:
    """Decoded RFVF binary frame pairing header metadata and payload bytes."""

    header: RFVFHeader
    payload: bytes


def _validate(version: int, codec: int, flags: int, reserved: int, size: int) -> None:
    if version != RFVF_VERSION:
        raise RFVFError(f"unsupported RFVF version {version}")
    if codec not in VALID_FRAME_CODECS:
        raise RFVFError(f"unknown RFVF frame codec {codec}")
    if reserved != 0 or flags & ~0x0F:
        raise RFVFError("invalid RFVF reserved byte or flags")
    if size > MAX_PAYLOAD:
        raise RFVFError(f"payload exceeds max {MAX_PAYLOAD} bytes ({size})")


def encode_rfvf(header: RFVFHeader, payload: Union[bytes, bytearray, memoryview]) -> bytes:
    """Serialize an RFVFHeader and payload into exact 36-byte big-endian wire format."""
    version = RFVF_VERSION if header.version == 0 else header.version
    _validate(version, header.codec, header.flags, header.reserved, memoryview(payload).nbytes)

    try:
        hdr_bytes = _HEADER_STRUCT.pack(
            RFVF_MAGIC,
            version,
            header.codec,
            header.flags,
            header.reserved,
            header.epoch,
            header.rev,
            header.samples_done,
            header.samples_target,
            header.width,
            header.height,
            header.elapsed_ms,
        )
    except struct.error as exc:
        raise RFVFError(f"RFVF header field out of range: {exc}") from exc

    return hdr_bytes + bytes(payload)


def decode_rfvf(raw: Union[bytes, bytearray, memoryview]) -> RFVFFrame:
    """Parse and validate a 36-byte big-endian RFVF binary frame."""
    view = memoryview(raw).cast("B")
    if len(view) < RFVF_HEADER_SIZE:
        raise RFVFError(f"short RFVF frame ({len(view)} < {RFVF_HEADER_SIZE})")

    (
        magic,
        version,
        codec,
        flags,
        reserved,
        epoch,
        rev,
        samples_done,
        samples_target,
        width,
        height,
        elapsed_ms,
    ) = _HEADER_STRUCT.unpack_from(view, 0)

    if magic not in (RFVF_MAGIC, RFVT_MAGIC):
        raise RFVFError(f"bad RFVF magic {magic!r}")
    hdr_size = RFVT_HEADER_SIZE if magic == RFVT_MAGIC else RFVF_HEADER_SIZE
    if len(view) < hdr_size:
        raise RFVFError(f"frame too short: {len(view)} < {hdr_size}")
    _validate(version, codec, flags, reserved, len(view) - hdr_size)

    hdr = RFVFHeader(
        version=version,
        codec=codec,
        flags=flags,
        reserved=reserved,
        epoch=epoch,
        rev=rev,
        samples_done=samples_done,
        samples_target=samples_target,
        width=width,
        height=height,
        elapsed_ms=elapsed_ms,
    )
    return RFVFFrame(header=hdr, payload=bytes(view[hdr_size:]))


def peek_rfvf_revision(raw: Union[bytes, bytearray, memoryview]) -> Tuple[int, int]:
    """Extract (epoch, rev) from a raw RFVF or RFVT frame without copying payload bytes."""
    view = memoryview(raw).cast("B")
    if len(view) < RFVF_HEADER_SIZE or bytes(view[:4]) not in (RFVF_MAGIC, RFVT_MAGIC):
        raise RFVFError("invalid RFVF frame header")
    hdr_size = RFVT_HEADER_SIZE if bytes(view[:4]) == RFVT_MAGIC else RFVF_HEADER_SIZE
    if len(view) < hdr_size:
        raise RFVFError("invalid RFVF frame header")
    _validate(view[4], view[5], view[6], view[7], len(view) - hdr_size)
    epoch, rev = _REV_STRUCT.unpack_from(view, 8)
    return int(epoch), int(rev)


class RFVFRevisionGuard:
    """Strict monotonic (epoch, rev, samples) guard preventing stale frame overwrite."""

    def __init__(self) -> None:
        self.high_water_epoch: int = 0
        self.high_water_rev: int = 0
        self.last_accepted_epoch: int = 0
        self.last_accepted_rev: int = 0
        self.last_accepted_samples: int = 0
        self.last_accepted_final: bool = False
        self.dropped_stale: int = 0

    def advance_target(self, epoch: int, rev: int) -> None:
        """Advance expected (epoch, rev) high-water mark when a newer diff is sent."""
        if (epoch, rev) > (self.high_water_epoch, self.high_water_rev):
            self.high_water_epoch = epoch
            self.high_water_rev = rev

    def accept(self, frame: Union[RFVFFrame, RFVFHeader, bytes, bytearray, memoryview]) -> bool:
        """Return True and advance state if frame is strictly fresh; otherwise drop & count."""
        if isinstance(frame, RFVFFrame):
            h = frame.header
        elif isinstance(frame, RFVFHeader):
            h = frame
        else:
            h = decode_rfvf(frame).header

        key = (h.epoch, h.rev)
        if key < (self.high_water_epoch, self.high_water_rev):
            self.dropped_stale += 1
            return False

        last_key = (self.last_accepted_epoch, self.last_accepted_rev)
        if key < last_key:
            self.dropped_stale += 1
            return False

        if key == last_key:
            if h.samples_done < self.last_accepted_samples:
                self.dropped_stale += 1
                return False
            if h.samples_done == self.last_accepted_samples:
                if self.last_accepted_final or not h.is_final:
                    self.dropped_stale += 1
                    return False

        self.last_accepted_epoch = h.epoch
        self.last_accepted_rev = h.rev
        self.last_accepted_samples = h.samples_done
        self.last_accepted_final = h.is_final
        if key > (self.high_water_epoch, self.high_water_rev):
            self.high_water_epoch = h.epoch
            self.high_water_rev = h.rev
        return True
