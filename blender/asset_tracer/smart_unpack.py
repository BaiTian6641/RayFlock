# SPDX-License-Identifier: GPL-3.0-or-later
"""Smart Unpack-to-CAS helper for isolated .blend snapshot copies.

NEVER execute this against an artist's live working .blend! It must only run
inside an isolated snapshot copy during CAS closure tracing. Packed images,
sounds, and fonts whose raw byte size meets or exceeds `min_bytes` (default
1 MiB) are extracted deterministically into CAS staging, rewritten to POSIX
`//cas/...` relative paths, and removed from the .blend (`unpack(method='REMOVE')`)
so repeated job submissions deduplicate large packed assets in CAS.
"""

from __future__ import annotations

from dataclasses import dataclass, field
import hashlib
import os
from pathlib import Path
import posixpath
import re
from typing import Callable, Optional

import bpy

from .path_utils import (
    CaseSafePathAllocator,
    blender_relative_path,
    build_cas_vpath,
    sanitize_filename,
    sanitize_virtual_path,
    sha256_bytes,
)

DEFAULT_SMART_UNPACK_MIN_BYTES = 1_048_576  # 1 MiB

_IMAGE_FORMAT_EXT = {
    "PNG": ".png",
    "JPEG": ".jpg",
    "JPEG2000": ".jp2",
    "OPEN_EXR": ".exr",
    "OPEN_EXR_MULTILAYER": ".exr",
    "WEBP": ".webp",
    "TIFF": ".tif",
    "TARGA": ".tga",
    "TARGA_RAW": ".tga",
    "BMP": ".bmp",
    "HDR": ".hdr",
    "CINEON": ".cin",
    "DPX": ".dpx",
    "IRIS": ".rgb",
}

_UDIM_IN_NAME_RE = re.compile(r"(.*?)([._-])?(1[0-9]{3})(\.[^.]+)$")


@dataclass
class UnpackedAsset:
    datablock_type: str  # "image", "udim_tile", "sound", "font"
    datablock_name: str
    virtual_path: str
    sha256: str
    size_bytes: int
    category: str
    staged_blob_path: Path


@dataclass
class SmartUnpackReport:
    assets: list[UnpackedAsset] = field(default_factory=list)
    unpacked_images: set[str] = field(default_factory=set)
    unpacked_sounds: set[str] = field(default_factory=set)
    unpacked_fonts: set[str] = field(default_factory=set)
    bytes_reclaimed: int = 0
    notes: list[str] = field(default_factory=list)


def _infer_image_ext(raw_bytes: bytes, img: bpy.types.Image) -> str:
    for candidate in (img.filepath, img.filepath_raw, img.name):
        if candidate:
            _, ext = posixpath.splitext(candidate.replace("\\", "/"))
            if ext and 2 <= len(ext) <= 8:
                return ext.lower()
    if raw_bytes.startswith(b"\x89PNG\r\n\x1a\n"):
        return ".png"
    if raw_bytes.startswith(b"\xff\xd8\xff"):
        return ".jpg"
    if raw_bytes.startswith(b"v/1\x01"):
        return ".exr"
    if raw_bytes[:4] == b"RIFF" and raw_bytes[8:12] == b"WEBP":
        return ".webp"
    if raw_bytes.startswith((b"II*\x00", b"MM\x00*")):
        return ".tif"
    if raw_bytes.startswith(b"#?RADIANCE"):
        return ".hdr"
    if raw_bytes.startswith(b"BM"):
        return ".bmp"
    return _IMAGE_FORMAT_EXT.get(getattr(img, "file_format", ""), ".png")


def _infer_sound_ext(raw_bytes: bytes, snd: bpy.types.Sound) -> str:
    for candidate in (snd.filepath, snd.name):
        if candidate:
            _, ext = posixpath.splitext(candidate.replace("\\", "/"))
            if ext and 2 <= len(ext) <= 8:
                return ext.lower()
    if raw_bytes[:4] == b"RIFF" and raw_bytes[8:12] == b"WAVE":
        return ".wav"
    if raw_bytes.startswith(b"OggS"):
        return ".ogg"
    if raw_bytes.startswith(b"fLaC"):
        return ".flac"
    if raw_bytes.startswith((b"ID3", b"\xff\xfb", b"\xff\xf3")):
        return ".mp3"
    return ".wav"


def _infer_font_ext(raw_bytes: bytes, font: bpy.types.VectorFont) -> str:
    for candidate in (font.filepath, font.name):
        if candidate and candidate != "<builtin>":
            _, ext = posixpath.splitext(candidate.replace("\\", "/"))
            if ext and 2 <= len(ext) <= 8:
                return ext.lower()
    if raw_bytes.startswith(b"OTTO"):
        return ".otf"
    if raw_bytes.startswith(b"wOF2"):
        return ".woff2"
    if raw_bytes.startswith(b"wOFF"):
        return ".woff"
    return ".ttf"


def _ensure_ext(name: str, ext: str) -> str:
    base = os.path.basename((name or "").replace("\\", "/"))
    stem, cur_ext = posixpath.splitext(base)
    if cur_ext.lower() == ext.lower():
        return base
    return (stem or base or "asset") + ext


def smart_unpack_to_cas(
    stage_bytes_fn: Callable[[bytes], tuple[str, int, Path]],
    allocator: CaseSafePathAllocator,
    *,
    from_blend_vpath: str = "main.blend",
    min_bytes: int = DEFAULT_SMART_UNPACK_MIN_BYTES,
    skip_images: Optional[set[str]] = None,
    isolated_snapshot_confirmed: bool = False,
) -> SmartUnpackReport:
    """Extract large packed images, sounds, and fonts from the open snapshot copy into CAS.

    Args:
        stage_bytes_fn: Callable storing raw bytes in CAS blob storage and returning
            `(sha256_hex, size_bytes, blob_path)`.
        allocator: Shared `CaseSafePathAllocator` preventing cross-OS case collisions.
        from_blend_vpath: Virtual path of the currently open .blend snapshot.
        min_bytes: Minimum packed payload size in bytes to unpack (default 1 MiB).
        skip_images: Local images whose newer pixels were extracted before saving.
        isolated_snapshot_confirmed: Guard requiring caller to confirm the currently
            open .blend is an isolated snapshot copy, never the artist's live file.
    """
    if not isolated_snapshot_confirmed:
        raise RuntimeError(
            "smart_unpack_to_cas refuses to mutate a live .blend; pass isolated_snapshot_confirmed=True "
            "only on an isolated snapshot copy"
        )
    if min_bytes < 0:
        raise ValueError("min_bytes must be >= 0")

    report = SmartUnpackReport()

    # 1. Packed Images (single and packed UDIM tiles)
    for img in list(bpy.data.images):
        if img.library is not None:
            continue
        if img.source == "VIEWER" or (skip_images and img.name in skip_images):
            continue

        packed_list = list(getattr(img, "packed_files", ()))
        if img.source == "TILED" and packed_list:
            tile_blobs: list[tuple[int, str, bytes]] = []
            tile_numbers = [t.number for t in img.tiles]
            for idx, pf in enumerate(packed_list):
                if pf.packed_file is None:
                    continue
                raw = bytes(pf.packed_file.data)
                pf_name = os.path.basename((pf.filepath or "").replace("\\", "/"))
                m = _UDIM_IN_NAME_RE.match(pf_name)
                if m:
                    tile_num = int(m.group(3))
                elif idx < len(tile_numbers):
                    tile_num = tile_numbers[idx]
                else:
                    tile_num = 1001 + idx
                tile_blobs.append((tile_num, pf_name, raw))

            total_size = sum(len(b) for _, _, b in tile_blobs)
            if not tile_blobs or total_size < min_bytes:
                continue

            tile_blobs.sort(key=lambda item: item[0])
            staged_tiles: list[tuple[int, str, str, int, Path]] = []
            for tile_num, pf_name, raw in tile_blobs:
                sha, sz, blob_path = stage_bytes_fn(raw)
                staged_tiles.append((tile_num, pf_name, sha, sz, blob_path))

            group_hash = hashlib.sha256(
                "|".join(f"{num}:{sha}" for num, _, sha, _, _ in staged_tiles).encode("utf-8")
            ).hexdigest()[:16]

            first_name = staged_tiles[0][1]
            ext = _infer_image_ext(tile_blobs[0][2], img)
            m0 = _UDIM_IN_NAME_RE.match(first_name)
            if m0:
                raw_stem = m0.group(1) or img.name or "udim"
                sep = m0.group(2) or "."
                ext = m0.group(4).lower()
            else:
                raw_stem = posixpath.splitext(img.name or "udim")[0] or "udim"
                sep = "."

            template_name = sanitize_filename(
                f"{raw_stem}{sep}<UDIM>{ext}",
                fallback=f"udim.<UDIM>{ext}",
                preserve_udim_tag=True,
            )
            template_vpath = f"cas/unpacked/udim/{group_hash}/{template_name}"

            for tile_num, _, sha, sz, blob_path in staged_tiles:
                tile_vpath = sanitize_virtual_path(template_vpath.replace("<UDIM>", str(tile_num)))
                tile_vpath = allocator.register_exact(tile_vpath, sha)
                report.assets.append(
                    UnpackedAsset(
                        datablock_type="udim_tile",
                        datablock_name=img.name,
                        virtual_path=tile_vpath,
                        sha256=sha,
                        size_bytes=sz,
                        category="udim",
                        staged_blob_path=blob_path,
                    )
                )

            rel_pattern = blender_relative_path(template_vpath, from_blend_vpath)
            img.filepath = rel_pattern
            img.unpack(method="REMOVE")
            img.filepath = rel_pattern
            report.unpacked_images.add(img.name)
            report.bytes_reclaimed += total_size
            continue

        if img.packed_file is None:
            continue
        raw = bytes(img.packed_file.data)
        if len(raw) < min_bytes:
            continue

        sha, sz, blob_path = stage_bytes_fn(raw)
        ext = _infer_image_ext(raw, img)
        candidate_name = _ensure_ext(img.filepath or img.name or "image", ext)
        preferred_vpath = build_cas_vpath("unpacked/images", sha, candidate_name)
        vpath = allocator.allocate_unique(preferred_vpath, sha)
        rel_path = blender_relative_path(vpath, from_blend_vpath)

        img.filepath = rel_path
        img.unpack(method="REMOVE")
        img.filepath = rel_path
        if img.source == "GENERATED":
            img.source = "FILE"

        report.assets.append(
            UnpackedAsset(
                datablock_type="image",
                datablock_name=img.name,
                virtual_path=vpath,
                sha256=sha,
                size_bytes=sz,
                category="image",
                staged_blob_path=blob_path,
            )
        )
        report.unpacked_images.add(img.name)
        report.bytes_reclaimed += sz

    # 2. Packed Sounds
    for snd in list(bpy.data.sounds):
        if snd.library is not None or snd.packed_file is None:
            continue
        raw = bytes(snd.packed_file.data)
        if len(raw) < min_bytes:
            continue

        sha, sz, blob_path = stage_bytes_fn(raw)
        ext = _infer_sound_ext(raw, snd)
        candidate_name = _ensure_ext(snd.filepath or snd.name or "sound", ext)
        preferred_vpath = build_cas_vpath("unpacked/audio", sha, candidate_name)
        vpath = allocator.allocate_unique(preferred_vpath, sha)
        rel_path = blender_relative_path(vpath, from_blend_vpath)

        snd.filepath = rel_path
        snd.unpack(method="REMOVE")
        snd.filepath = rel_path

        report.assets.append(
            UnpackedAsset(
                datablock_type="sound",
                datablock_name=snd.name,
                virtual_path=vpath,
                sha256=sha,
                size_bytes=sz,
                category="audio",
                staged_blob_path=blob_path,
            )
        )
        report.unpacked_sounds.add(snd.name)
        report.bytes_reclaimed += sz

    # 3. Packed Fonts (strictly skipping <builtin>)
    for font in list(bpy.data.fonts):
        if font.library is not None or font.packed_file is None:
            continue
        if (font.filepath or "").strip() == "<builtin>":
            continue
        raw = bytes(font.packed_file.data)
        if len(raw) < min_bytes:
            continue

        sha, sz, blob_path = stage_bytes_fn(raw)
        ext = _infer_font_ext(raw, font)
        candidate_name = _ensure_ext(font.filepath or font.name or "font", ext)
        preferred_vpath = build_cas_vpath("unpacked/fonts", sha, candidate_name)
        vpath = allocator.allocate_unique(preferred_vpath, sha)
        rel_path = blender_relative_path(vpath, from_blend_vpath)

        font.filepath = rel_path
        font.unpack(method="REMOVE")
        font.filepath = rel_path

        report.assets.append(
            UnpackedAsset(
                datablock_type="font",
                datablock_name=font.name,
                virtual_path=vpath,
                sha256=sha,
                size_bytes=sz,
                category="font",
                staged_blob_path=blob_path,
            )
        )
        report.unpacked_fonts.add(font.name)
        report.bytes_reclaimed += sz

    if report.assets:
        report.notes.append(
            f"Smart Unpack-to-CAS extracted {len(report.assets)} packed asset(s) "
            f"({report.bytes_reclaimed} bytes, threshold={min_bytes} bytes)"
        )
    return report
