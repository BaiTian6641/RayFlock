# SPDX-License-Identifier: GPL-3.0-or-later
"""RFVF v1. The JSON endpoint encodes Go BinaryFrameHeader with exported Go names."""

import base64
from dataclasses import dataclass
import struct

HEADER = struct.Struct(">4sBBBB I Q I I H H I")
MAX_PAYLOAD = 64 << 20
WEBP, RGBA8, RGBA16F_ZSTD, PNG = range(1, 5)
FINAL, DENOISED, ALPHA, DISPLAY = 1, 2, 4, 8


@dataclass(frozen=True)
class Frame:
    version: int
    codec: int
    flags: int
    reserved: int
    epoch: int
    rev: int
    samples_done: int
    samples_target: int
    width: int
    height: int
    elapsed_ms: int
    payload: bytes
    seq: int = 0

    def __post_init__(self):
        if self.version != 1 or self.codec not in (WEBP, RGBA8, RGBA16F_ZSTD, PNG):
            raise ValueError("Unsupported RFVF version or codec")
        if self.reserved != 0 or self.flags & ~0x0F or not self.width or not self.height:
            raise ValueError("Invalid RFVF reserved fields or dimensions")
        if not 0 < len(self.payload) <= MAX_PAYLOAD:
            raise ValueError("Invalid RFVF payload length")
        if self.codec == RGBA8 and len(self.payload) != self.width * self.height * 4:
            raise ValueError("Invalid RGBA8 buffer length")


def parse_frame(raw, seq=0):
    raw = memoryview(raw).cast("B")
    if not HEADER.size <= len(raw) <= HEADER.size + MAX_PAYLOAD:
        raise ValueError("Invalid RFVF frame length")
    magic, *fields = HEADER.unpack_from(raw)
    if magic != b"RFVF":
        raise ValueError("Invalid RFVF magic")
    return Frame(*fields, bytes(raw[HEADER.size:]), seq)


def parse_poll(response):
    """Read an inline payload or the Companion's atomically replaced file slot."""
    size = response["payload_size"]
    if not 0 < size <= MAX_PAYLOAD:
        raise ValueError("Invalid frame slot length")
    if response.get("payload_base64"):
        if len(response["payload_base64"]) != 4 * ((size + 2) // 3):
            raise ValueError("Invalid encoded frame slot length")
        data = base64.b64decode(response["payload_base64"], validate=True)
    else:
        with open(response["payload_file_path"], "rb") as stream:
            data = stream.read(size + 1)
    if len(data) != size:
        raise ValueError("Frame slot changed during poll")
    h = response["header"]
    names = ("Version", "Codec", "Flags", "Reserved", "Epoch", "Rev", "SamplesDone",
             "SamplesTarget", "Width", "Height", "ElapsedMS")
    fields = [h[name] for name in names]
    HEADER.pack(b"RFVF", *fields)  # enforce the same integer bounds as binary mode
    return Frame(*fields, data, response["frame_seq"])


class FrameFence:
    """Advance when sending an edit, even before its first frame arrives."""

    def __init__(self, epoch=0, rev=0):
        self.revision = (epoch, rev)
        self.samples = -1
        self.final = False

    def advance(self, epoch, rev):
        if (epoch, rev) > self.revision:
            self.revision = (epoch, rev)
            self.samples, self.final = -1, False

    def accept(self, frame):
        if (frame.epoch, frame.rev) < self.revision:
            return False
        self.advance(frame.epoch, frame.rev)
        if frame.samples_done < self.samples or self.final:
            return False
        self.samples, self.final = frame.samples_done, bool(frame.flags & FINAL)
        return True
