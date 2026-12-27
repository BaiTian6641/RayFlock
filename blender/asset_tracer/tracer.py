# SPDX-License-Identifier: GPL-3.0-or-later
"""RayFlock 9-Category Pre-Open CAS Asset Closure & Bottom-Up DAG Rewriter.

CLI usage:
    blender --background --factory-startup --disable-autoexec \
        --python blender/asset_tracer/tracer.py -- \
        --blend /path/to/main.blend --output-dir /path/to/staging \
        [--smart-unpack] [--smart-unpack-min-bytes 1048576] \
        [--ocio-config /path/to/config.ocio] [--dirty-map /path/to/dirty.json]

Use --allow-missing only for diagnostic inspection of incomplete closures.

Also importable inside Blender via `trace_current_blend(...)` and
`trace_blend_file(...)`.
"""

from __future__ import annotations

import argparse
from dataclasses import dataclass, field
import hashlib
import json
import os
from pathlib import Path
import posixpath
import re
import shutil
import subprocess
import sys
import tempfile
from typing import Any, Generator, Optional

import bpy
import numpy as np

# Only the standalone Blender child needs a search path. The Extension loads
# this file as a private package so all helpers come from the selected tree.
if not __package__:
    sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
    __package__ = "asset_tracer"

from .ocio_tracer import trace_ocio_config
from .path_utils import (
    CaseSafePathAllocator,
    TX_CACHE_DIR_NAME,
    blender_relative_path,
    build_cas_vpath,
    canonical_manifest_bytes,
    check_case_collisions,
    sanitize_filename,
    sanitize_segment,
    sanitize_virtual_path,
    sha256_bytes,
    sha256_file_and_size,
    validate_manifest,
)
from .smart_unpack import DEFAULT_SMART_UNPACK_MIN_BYTES, smart_unpack_to_cas
from .usd_tracer import (
    ALEMBIC_EXTENSIONS,
    USD_EXTENSIONS,
    discover_numbered_sequence,
    trace_alembic_dependencies,
    trace_usd_dependencies,
)

TRACE_JSON_MARKER = "RAYFLOCK_TRACE_JSON:"

_UDIM_FILENAME_RE = re.compile(r"^(.*?)([._-])?(1[0-9]{3})(\.[^.]+)$")
_OSL_INCLUDE_RE = re.compile(r'^\s*#\s*include\s*"([^"\r\n]+)"', re.MULTILINE)


class BlobStage:
    """Content-addressed local staging directory (`<output_dir>/blobs/<sha[:2]>/<sha>`)."""

    def __init__(self, output_dir: Path) -> None:
        self.output_dir = output_dir.resolve()
        self.blobs_dir = self.output_dir / "blobs"
        self.blobs_dir.mkdir(parents=True, exist_ok=True)
        self.allocator = CaseSafePathAllocator()
        self._entries: dict[str, dict[str, Any]] = {}

    def blob_path(self, sha256_hex: str) -> Path:
        return self.blobs_dir / sha256_hex[:2] / sha256_hex

    def stage_file(self, src_path: Path) -> tuple[str, int, Path]:
        sha, size = sha256_file_and_size(src_path)
        dst = self.blob_path(sha)
        if dst.is_file() and dst.stat().st_size == size:
            return sha, size, dst
        dst.parent.mkdir(parents=True, exist_ok=True)
        fd, tmp_name = tempfile.mkstemp(prefix=".rf_blob_", dir=str(dst.parent))
        os.close(fd)
        tmp_path = Path(tmp_name)
        try:
            shutil.copy2(src_path, tmp_path)
            os.replace(tmp_path, dst)
        finally:
            if tmp_path.exists():
                tmp_path.unlink(missing_ok=True)
        return sha, size, dst

    def stage_bytes(self, data: bytes) -> tuple[str, int, Path]:
        sha = sha256_bytes(data)
        size = len(data)
        dst = self.blob_path(sha)
        if dst.is_file() and dst.stat().st_size == size:
            return sha, size, dst
        dst.parent.mkdir(parents=True, exist_ok=True)
        fd, tmp_name = tempfile.mkstemp(prefix=".rf_blob_", dir=str(dst.parent))
        try:
            with os.fdopen(fd, "wb") as fh:
                fh.write(data)
            os.replace(tmp_name, dst)
        finally:
            if os.path.exists(tmp_name):
                os.unlink(tmp_name)
        return sha, size, dst

    def register_entry(
        self,
        virtual_path: str,
        sha256_hex: str,
        size_bytes: int,
        category: str,
        blob_path: Path,
        *,
        exact: bool = True,
    ) -> str:
        if exact:
            vp = self.allocator.register_exact(virtual_path, sha256_hex)
        else:
            vp = self.allocator.allocate_unique(virtual_path, sha256_hex)
        self._entries[vp] = {
            "virtual_path": vp,
            "sha256": sha256_hex,
            "size_bytes": size_bytes,
            "category": category,
            "local_path": str(blob_path),
        }
        return vp

    def stage_single_asset(
        self,
        src_path: Path,
        subdir: str,
        category: str,
        *,
        filename_override: Optional[str] = None,
    ) -> str:
        sha, size, blob = self.stage_file(src_path)
        preferred = build_cas_vpath(subdir, sha, filename_override or src_path.name)
        return self.register_entry(preferred, sha, size, category, blob, exact=False)

    def stage_directory_tree(
        self,
        src_dir: Path,
        cas_prefix: str,
        category: str,
        *,
        allowed_suffixes: Optional[set[str]] = None,
        file_filter: Optional[Any] = None,
    ) -> tuple[Optional[str], int]:
        """Stage regular files contained inside src_dir under `cas/<cas_prefix>/<group_hash>/...`."""
        src_root = src_dir.resolve()
        all_files = []
        for p in sorted(src_dir.rglob("*")):
            if not p.is_file():
                continue
            rp = p.resolve()
            if not rp.is_relative_to(src_root):
                continue
            rel = rp.relative_to(src_root)
            if file_filter is not None:
                if not file_filter(rel):
                    continue
            elif allowed_suffixes is not None and rp.suffix.lower() not in allowed_suffixes:
                continue
            all_files.append(rp)
        if not all_files:
            return None, 0

        hashed: list[tuple[Path, str, int, Path]] = []
        hash_parts: list[str] = []
        root_resolved = src_dir.resolve()
        for fpath in all_files:
            sha, size, blob = self.stage_file(fpath)
            rel = fpath.relative_to(root_resolved)
            hashed.append((rel, sha, size, blob))
            hash_parts.append(f"{rel.as_posix()}:{sha}")

        group_hash = hashlib.sha256("|".join(hash_parts).encode("utf-8")).hexdigest()[:16]
        base_vdir = sanitize_virtual_path(f"cas/{cas_prefix}/{group_hash}")
        for rel, sha, size, blob in hashed:
            segs = [sanitize_segment(s, fallback="dir") for s in rel.parts[:-1]]
            segs.append(sanitize_filename(rel.parts[-1], fallback="cache"))
            vpath = sanitize_virtual_path(posixpath.join(base_vdir, *segs))
            self.register_entry(vpath, sha, size, category, blob, exact=True)
        return base_vdir, len(hashed)

    def manifest_entries(self) -> list[dict[str, Any]]:
        return [
            {
                "virtual_path": item["virtual_path"],
                "sha256": item["sha256"],
                "size_bytes": item["size_bytes"],
                "category": item["category"],
            }
            for item in sorted(self._entries.values(), key=lambda x: x["virtual_path"])
        ]

    def staged_files_list(self) -> list[dict[str, Any]]:
        return [
            dict(item)
            for item in sorted(self._entries.values(), key=lambda x: x["virtual_path"])
        ]

    def verify_integrity(self) -> None:
        """Step 4: Confirm every manifest entry exists in CAS storage and matches its SHA-256."""
        for vp, item in sorted(self._entries.items()):
            blob = Path(item["local_path"])
            if not blob.is_file():
                raise RuntimeError(f"integrity failure: missing staged blob for {vp}: {blob}")
            actual_sha, actual_size = sha256_file_and_size(blob)
            if actual_sha != item["sha256"] or actual_size != item["size_bytes"]:
                raise RuntimeError(
                    f"integrity failure for {vp}: expected ({item['sha256']}, {item['size_bytes']}), "
                    f"got ({actual_sha}, {actual_size})"
                )


@dataclass
class PreflightState:
    has_cryptomatte: bool = False
    requires_osl: bool = False
    has_compositor: bool = False
    uses_texture_cache: bool = False
    detected_blender_tx_dirs: list[str] = field(default_factory=list)
    missing_files: list[str] = field(default_factory=list)
    warnings: list[str] = field(default_factory=list)
    notes: list[str] = field(default_factory=list)
    dirty_images_extracted: list[str] = field(default_factory=list)
    unpacked_assets: list[dict[str, Any]] = field(default_factory=list)
    library_cycles: list[dict[str, str]] = field(default_factory=list)
    dag_order: list[str] = field(default_factory=list)

    def add_missing(self, item: str) -> None:
        if item not in self.missing_files:
            self.missing_files.append(item)

    def add_warning(self, msg: str) -> None:
        if msg not in self.warnings:
            self.warnings.append(msg)

    def add_note(self, msg: str) -> None:
        if msg not in self.notes:
            self.notes.append(msg)


def resolve_blender_path(raw_path: str, base_dir: Optional[Path]) -> Optional[Path]:
    """Resolve a Blender absolute or `//` relative path against the owning .blend's source dir."""
    if not raw_path:
        return None
    stripped = raw_path.strip()
    if not stripped or stripped == "<builtin>":
        return None
    if stripped.startswith("//"):
        norm_rel = stripped.replace("\\", "/")
        start_arg = str(base_dir) if base_dir is not None else None
        resolved_str = (
            bpy.path.abspath(norm_rel, start=start_arg)
            if start_arg
            else bpy.path.abspath(norm_rel)
        )
        return Path(resolved_str).resolve()
    return Path(stripped).expanduser().resolve()


def extract_dirty_images(dirty_dir: Path) -> dict[str, dict[str, Any]]:
    """Step 1a: Extract all unsaved `img.is_dirty` local images WITHOUT mutating live datablocks.

    Returns a mapping `image_name -> {path, colorspace, alpha_mode, is_float}` suitable
    for passing into the isolated snapshot rewriter.
    """
    dirty_dir = Path(dirty_dir).resolve()
    extracted: dict[str, dict[str, Any]] = {}

    for img in list(bpy.data.images):
        if img.library is not None:
            continue
        if img.source == "VIEWER" or getattr(img, "is_runtime_data", False) or not img.is_dirty:
            continue
        if img.source == "TILED" and len(getattr(img, "tiles", ())) > 1:
            raise ValueError(f"Save modified UDIM image tiles before submitting: {img.name}")
        if not img.has_data:
            raise ValueError(f"Cannot read modified pixels for {img.name}")
        width, height = int(img.size[0]), int(img.size[1])
        channels = int(getattr(img, "channels", 4) or 4)
        if width <= 0 or height <= 0:
            raise ValueError(f"Invalid modified image size for {img.name}")

        dirty_dir.mkdir(parents=True, exist_ok=True)
        is_float = bool(getattr(img, "is_float", False))
        ext = ".exr" if is_float else ".png"
        file_format = "OPEN_EXR" if is_float else "PNG"
        safe_stem = sanitize_segment(posixpath.splitext(img.name)[0] or img.name, fallback="dirty_img")
        name_hash = hashlib.sha256(img.name.encode("utf-8")).hexdigest()[:8]
        out_path = dirty_dir / f"{safe_stem}_{name_hash}{ext}"

        pixel_count = width * height * channels
        buf = np.empty(pixel_count, dtype=np.float32)
        img.pixels.foreach_get(buf)

        wrote_with_oiio = False
        if is_float:
            try:
                import OpenImageIO as oiio

                # Write raw float32 pixels verbatim via OpenImageIO (top-to-bottom)
                # to prevent Blender's Image.save() from applying an extra colorspace gamma encode.
                arr = np.ascontiguousarray(buf.reshape((height, width, channels))[::-1])
                spec = oiio.ImageSpec(width, height, channels, oiio.FLOAT)
                spec.attribute("compression", "zip")
                out = oiio.ImageOutput.create(str(out_path))
                if out is not None and out.open(str(out_path), spec):
                    try:
                        if out.write_image(arr):
                            wrote_with_oiio = True
                    finally:
                        out.close()
            except Exception:
                wrote_with_oiio = False

        if not wrote_with_oiio:
            tmp_img = bpy.data.images.new(
                f"__rayflock_dirty_export_{name_hash}",
                width=width,
                height=height,
                alpha=(channels >= 4),
                float_buffer=is_float,
            )
            try:
                try:
                    tmp_img.colorspace_settings.name = img.colorspace_settings.name
                except Exception:
                    pass
                try:
                    tmp_img.alpha_mode = img.alpha_mode
                except Exception:
                    pass
                tmp_img.pixels.foreach_set(buf)
                tmp_img.filepath_raw = str(out_path)
                tmp_img.file_format = file_format
                tmp_img.save()
            finally:
                bpy.data.images.remove(tmp_img)

        extracted[img.name] = {
            "path": str(out_path),
            "colorspace": getattr(img.colorspace_settings, "name", "sRGB"),
            "alpha_mode": getattr(img, "alpha_mode", "STRAIGHT"),
            "is_float": is_float,
        }

    return extracted


def create_safe_snapshot(snapshot_path: Path) -> Path:
    """Step 1b: Save an uncompressed copy without mutating artist's working .blend path or relative links."""
    snapshot_path = Path(snapshot_path).resolve()
    snapshot_path.parent.mkdir(parents=True, exist_ok=True)
    result = bpy.ops.wm.save_as_mainfile(
        filepath=str(snapshot_path),
        copy=True,
        relative_remap=False,
        compress=False,
    )
    if "FINISHED" not in result:
        raise RuntimeError(f"save_as_mainfile(copy=True) failed for {snapshot_path}")
    return snapshot_path


def _check_blender_tx_sibling(img_path: Path, preflight: PreflightState) -> None:
    tx_dir = img_path.parent / "blender_tx"
    if tx_dir.is_dir():
        tx_str = str(tx_dir.resolve())
        if tx_str not in preflight.detected_blender_tx_dirs:
            preflight.detected_blender_tx_dirs.append(tx_str)


def _trace_udim_image(
    img: bpy.types.Image,
    base_dir: Optional[Path],
    from_blend_vpath: str,
    stage: BlobStage,
    preflight: PreflightState,
) -> None:
    abs_pattern = resolve_blender_path(img.filepath, base_dir)
    if abs_pattern is None:
        return
    tile_numbers = sorted({int(t.number) for t in img.tiles})
    if not tile_numbers:
        tile_numbers = [1001]

    raw_str = str(abs_pattern)
    parent_dir = abs_pattern.parent
    fname = abs_pattern.name

    if "<UDIM>" in fname:
        template_name = fname
    else:
        m = _UDIM_FILENAME_RE.match(fname)
        if m:
            prefix, sep, _num, ext = m.groups()
            template_name = f"{prefix}{sep or ''}<UDIM>{ext}"
        else:
            replaced = False
            template_name = fname
            for tnum in tile_numbers:
                token = str(tnum)
                if token in fname:
                    template_name = fname.replace(token, "<UDIM>", 1)
                    replaced = True
                    break
            if not replaced:
                stem, ext = posixpath.splitext(fname)
                template_name = f"{stem}.<UDIM>{ext}"

    found_tiles: list[tuple[int, Path, str, int, Path]] = []
    for tnum in tile_numbers:
        tile_file = parent_dir / template_name.replace("<UDIM>", str(tnum))
        if tile_file.is_file():
            _check_blender_tx_sibling(tile_file, preflight)
            sha, size, blob = stage.stage_file(tile_file)
            found_tiles.append((tnum, tile_file, sha, size, blob))
        else:
            preflight.add_missing(f"UDIM:{img.name}:{tile_file}")

    if not found_tiles:
        return

    group_hash = hashlib.sha256(
        "|".join(f"{tnum}:{sha}" for tnum, _, sha, _, _ in found_tiles).encode("utf-8")
    ).hexdigest()[:16]

    safe_template = sanitize_filename(template_name, fallback="tile.<UDIM>.png", preserve_udim_tag=True)
    vpath_template = f"cas/udim/{group_hash}/{safe_template}"

    for tnum, _tile_file, sha, size, blob in found_tiles:
        concrete_vp = sanitize_virtual_path(vpath_template.replace("<UDIM>", str(tnum)))
        stage.register_entry(concrete_vp, sha, size, "udim", blob, exact=True)

    img.filepath = blender_relative_path(vpath_template, from_blend_vpath)


def _trace_sequence_files(
    first_file: Path,
    cas_subdir: str,
    category: str,
    stage: BlobStage,
) -> Optional[str]:
    """Stage a numbered sequence preserving exact frame filenames; returns vpath of `first_file`."""
    candidates = discover_numbered_sequence(first_file)
    if not candidates:
        return None
    hashed = [(p, *stage.stage_file(p)) for p in candidates]
    group_hash = hashlib.sha256(
        "|".join(f"{p.name}:{sha}" for p, sha, _, _ in hashed).encode("utf-8")
    ).hexdigest()[:16]

    target_vpath: Optional[str] = None
    first_resolved = first_file.resolve()
    for p, sha, size, blob in hashed:
        safe_name = sanitize_filename(p.name, fallback="frame")
        vp = sanitize_virtual_path(f"cas/{cas_subdir}/{group_hash}/{safe_name}")
        stage.register_entry(vp, sha, size, category, blob, exact=True)
        if p == first_resolved:
            target_vpath = vp
    return target_vpath or sanitize_virtual_path(
        f"cas/{cas_subdir}/{group_hash}/{sanitize_filename(first_file.name, fallback='frame')}"
    )


def _trace_category1_images(
    base_dir: Optional[Path],
    from_blend_vpath: str,
    stage: BlobStage,
    preflight: PreflightState,
    dirty_map: dict[str, dict[str, Any]],
    skip_names: set[str],
) -> None:
    for img in list(bpy.data.images):
        if img.library is not None or img.source == "VIEWER":
            continue
        # Handle Step-1 extracted dirty images first.
        if img.name in dirty_map:
            info = dirty_map[img.name]
            dirty_file = Path(info["path"])
            if dirty_file.is_file():
                vpath = stage.stage_single_asset(
                    dirty_file,
                    "images",
                    "image",
                    filename_override=dirty_file.name,
                )
                rel = blender_relative_path(vpath, from_blend_vpath)
                if img.packed_file is not None or len(getattr(img, "packed_files", ())) > 0:
                    img.unpack(method="REMOVE")
                img.source = "FILE"
                img.filepath = rel
                try:
                    if info.get("colorspace"):
                        img.colorspace_settings.name = info["colorspace"]
                except Exception:
                    pass
                try:
                    if info.get("alpha_mode"):
                        img.alpha_mode = info["alpha_mode"]
                except Exception:
                    pass
                preflight.dirty_images_extracted.append(img.name)
                continue
            preflight.add_missing(f"DIRTY_IMAGE:{img.name}:{dirty_file}")
            continue

        # Generated procedural images without external file remain internal.
        if img.name in skip_names or img.source == "GENERATED":
            continue
        # Still-packed images (below smart_unpack threshold or smart_unpack disabled) stay inside .blend.
        if img.packed_file is not None or len(getattr(img, "packed_files", ())) > 0:
            continue
        if not img.filepath:
            continue

        if img.source == "TILED":
            _trace_udim_image(img, base_dir, from_blend_vpath, stage, preflight)
            continue

        abs_path = resolve_blender_path(img.filepath, base_dir)
        if abs_path is None:
            continue

        if img.source == "SEQUENCE":
            if abs_path.is_file():
                _check_blender_tx_sibling(abs_path, preflight)
                vpath = _trace_sequence_files(abs_path, "sequences", "sequence", stage)
                if vpath:
                    img.filepath = blender_relative_path(vpath, from_blend_vpath)
            else:
                preflight.add_missing(f"IMAGE_SEQ:{img.name}:{abs_path}")
            continue

        if not abs_path.is_file():
            preflight.add_missing(f"IMAGE:{img.name}:{abs_path}")
            continue

        _check_blender_tx_sibling(abs_path, preflight)
        if img.source == "MOVIE":
            vpath = stage.stage_single_asset(abs_path, "sequences", "sequence")
        else:
            vpath = stage.stage_single_asset(abs_path, "images", "image")
        img.filepath = blender_relative_path(vpath, from_blend_vpath)


def _trace_category2_movieclips_and_vse(
    base_dir: Optional[Path],
    from_blend_vpath: str,
    stage: BlobStage,
    preflight: PreflightState,
) -> None:
    # MovieClips
    for clip in list(bpy.data.movieclips):
        if clip.library is not None or not clip.filepath:
            continue
        abs_path = resolve_blender_path(clip.filepath, base_dir)
        if abs_path is None or not abs_path.is_file():
            preflight.add_missing(f"MOVIECLIP:{clip.name}:{clip.filepath}")
            continue
        if clip.source == "SEQUENCE":
            vpath = _trace_sequence_files(abs_path, "sequences", "sequence", stage)
            if vpath:
                clip.filepath = blender_relative_path(vpath, from_blend_vpath)
        else:
            vpath = stage.stage_single_asset(abs_path, "sequences", "sequence")
            clip.filepath = blender_relative_path(vpath, from_blend_vpath)

    # VSE Strips (Blender 5.x `strips_all`/`strips` + Blender 4.x `sequences_all`/`sequences`)
    for scene in list(bpy.data.scenes):
        if scene.library is not None:
            continue
        se = getattr(scene, "sequence_editor", None)
        if se is None:
            continue
        strips = getattr(se, "strips_all", None)
        if strips is None:
            strips = getattr(se, "sequences_all", None)
        if strips is None:
            strips = getattr(se, "strips", None)
        if strips is None:
            strips = getattr(se, "sequences", ())
        for strip in list(strips):
            stype = getattr(strip, "type", "")
            if stype == "IMAGE":
                raw_dir = getattr(strip, "directory", "")
                dir_abs = resolve_blender_path(raw_dir, base_dir)
                elements = list(getattr(strip, "elements", ()))
                if dir_abs is None or not dir_abs.is_dir():
                    preflight.add_missing(f"VSE_IMAGE_DIR:{strip.name}:{raw_dir}")
                    continue
                found_elems: list[tuple[Any, Path, str, int, Path]] = []
                for el in elements:
                    fpath = (dir_abs / el.filename).resolve()
                    if fpath.is_file():
                        sha, size, blob = stage.stage_file(fpath)
                        found_elems.append((el, fpath, sha, size, blob))
                    else:
                        preflight.add_missing(f"VSE_IMAGE:{strip.name}:{fpath}")
                if not found_elems:
                    continue
                group_hash = hashlib.sha256(
                    "|".join(f"{el.filename}:{sha}" for el, _, sha, _, _ in found_elems).encode("utf-8")
                ).hexdigest()[:16]
                vdir = sanitize_virtual_path(f"cas/sequences/{group_hash}")
                for el, _fpath, sha, size, blob in found_elems:
                    safe_el = sanitize_filename(el.filename, fallback="frame.png")
                    vp = sanitize_virtual_path(f"{vdir}/{safe_el}")
                    stage.register_entry(vp, sha, size, "sequence", blob, exact=True)
                    if el.filename != safe_el:
                        el.filename = safe_el
                strip.directory = blender_relative_path(vdir, from_blend_vpath, trailing_slash=True)
            elif stype == "MOVIE":
                raw_fp = getattr(strip, "filepath", "")
                if not raw_fp:
                    continue
                abs_path = resolve_blender_path(raw_fp, base_dir)
                if abs_path is None or not abs_path.is_file():
                    preflight.add_missing(f"VSE_MOVIE:{strip.name}:{raw_fp}")
                    continue
                vpath = stage.stage_single_asset(abs_path, "sequences", "sequence")
                strip.filepath = blender_relative_path(vpath, from_blend_vpath)


def _trace_category3_volumes(
    base_dir: Optional[Path],
    from_blend_vpath: str,
    stage: BlobStage,
    preflight: PreflightState,
) -> None:
    for vol in list(bpy.data.volumes):
        if vol.library is not None:
            continue
        if getattr(vol, "packed_file", None) is not None:
            continue
        if not vol.filepath:
            continue
        abs_path = resolve_blender_path(vol.filepath, base_dir)
        if abs_path is None or not abs_path.is_file():
            preflight.add_missing(f"VDB:{vol.name}:{vol.filepath}")
            continue

        is_seq = bool(getattr(vol, "is_sequence", False))
        siblings = discover_numbered_sequence(abs_path)
        if is_seq or len(siblings) > 1:
            vpath = _trace_sequence_files(abs_path, "vdb", "vdb", stage)
            if vpath:
                vol.filepath = blender_relative_path(vpath, from_blend_vpath)
        else:
            vpath = stage.stage_single_asset(abs_path, "vdb", "vdb")
            vol.filepath = blender_relative_path(vpath, from_blend_vpath)


def _trace_category4_alembic_and_usd(
    base_dir: Optional[Path],
    from_blend_vpath: str,
    stage: BlobStage,
    preflight: PreflightState,
) -> None:
    for cf in list(bpy.data.cache_files):
        if cf.library is not None or not cf.filepath:
            continue
        abs_path = resolve_blender_path(cf.filepath, base_dir)
        if abs_path is None or not abs_path.is_file():
            preflight.add_missing(f"CACHE_FILE:{cf.name}:{cf.filepath}")
            continue

        ext = abs_path.suffix.lower()
        if ext in USD_EXTENSIONS:
            usd_res = trace_usd_dependencies(abs_path)
            for note in usd_res.notes:
                preflight.add_note(note)
            for miss in usd_res.missing_files:
                preflight.add_missing(f"USD:{cf.name}:{miss}")
            for item in usd_res.files:
                sha, size, blob = stage.stage_file(item.local_path)
                stage.register_entry(item.virtual_path, sha, size, item.category, blob, exact=True)
            if usd_res.root_vpath:
                cf.filepath = blender_relative_path(usd_res.root_vpath, from_blend_vpath)
        elif ext in ALEMBIC_EXTENSIONS:
            abc_res = trace_alembic_dependencies(
                abs_path, is_sequence=bool(getattr(cf, "is_sequence", False))
            )
            for miss in abc_res.missing_files:
                preflight.add_missing(f"ALEMBIC:{cf.name}:{miss}")
            for item in abc_res.files:
                sha, size, blob = stage.stage_file(item.local_path)
                stage.register_entry(item.virtual_path, sha, size, item.category, blob, exact=True)
            if abc_res.root_vpath:
                cf.filepath = blender_relative_path(abc_res.root_vpath, from_blend_vpath)
        else:
            vpath = stage.stage_single_asset(abs_path, "caches", "cache")
            cf.filepath = blender_relative_path(vpath, from_blend_vpath)


def _iter_point_caches() -> list[tuple[str, Any]]:
    caches: list[tuple[str, Any]] = []
    for obj in list(bpy.data.objects):
        if obj.library is not None:
            continue
        for mod in list(obj.modifiers):
            pc = getattr(mod, "point_cache", None)
            if pc is not None:
                caches.append((f"{obj.name}.{mod.name}", pc))
            if mod.type == "DYNAMIC_PAINT" and getattr(mod, "canvas_settings", None):
                for surf in getattr(mod.canvas_settings, "canvas_surfaces", ()):
                    if getattr(surf, "point_cache", None) is not None:
                        caches.append((f"{obj.name}.{mod.name}.{surf.name}", surf.point_cache))
        for ps in list(getattr(obj, "particle_systems", ())):
            if getattr(ps, "point_cache", None) is not None:
                caches.append((f"{obj.name}.{ps.name}", ps.point_cache))
    for scene in list(bpy.data.scenes):
        if scene.library is not None:
            continue
        rbw = getattr(scene, "rigidbody_world", None)
        if rbw is not None and getattr(rbw, "point_cache", None) is not None:
            caches.append((f"{scene.name}.RigidBodyWorld", rbw.point_cache))
    return caches


def _trace_category5_bakes_fluid_pointcache(
    base_dir: Optional[Path],
    source_blend_stem: str,
    from_blend_vpath: str,
    stage: BlobStage,
    preflight: PreflightState,
) -> None:
    default_blendcache_dir = (
        (base_dir / f"blendcache_{source_blend_stem}") if (base_dir and source_blend_stem) else None
    )

    # Geometry / Simulation Nodes Bake & Mantaflow Fluid
    for obj in list(bpy.data.objects):
        if obj.library is not None:
            continue
        for mod in list(obj.modifiers):
            if mod.type == "NODES":
                gn_exts = {".blob", ".meta", ".bphys", ".vdb"}

                def _allow_gn_bake_file(rel: Path) -> bool:
                    suf = rel.suffix.lower()
                    if suf in gn_exts:
                        return True
                    if suf == ".json":
                        return "meta" in (part.lower() for part in rel.parts[:-1]) or rel.stem.isdigit()
                    return False

                mod_target = getattr(mod, "bake_target", "DISK")
                bakes = list(getattr(mod, "bakes", ()))

                def _effective_target(bake_obj: Any) -> str:
                    bt = getattr(bake_obj, "bake_target", "INHERIT")
                    return mod_target if bt == "INHERIT" else bt

                has_explicit_disk_bake = any(_effective_target(b) == "DISK" for b in bakes)
                mod_bake_dir = getattr(mod, "bake_directory", "")
                if mod_bake_dir:
                    abs_dir = resolve_blender_path(mod_bake_dir, base_dir)
                    if abs_dir is not None and abs_dir.is_dir():
                        if has_explicit_disk_bake or abs_dir.resolve().is_relative_to(base_dir.resolve()):
                            vdir, count = stage.stage_directory_tree(
                                abs_dir, "caches", "cache", file_filter=_allow_gn_bake_file
                            )
                            if vdir and count > 0:
                                mod.bake_directory = blender_relative_path(vdir, from_blend_vpath)
                    elif abs_dir is not None and has_explicit_disk_bake:
                        preflight.add_missing(f"GN_BAKE_DIR:{obj.name}.{mod.name}:{mod_bake_dir}")

                for bake in bakes:
                    if (_effective_target(bake) != "PACKED"
                            and getattr(bake, "use_custom_path", False)
                            and getattr(bake, "directory", "")):
                        abs_dir = resolve_blender_path(bake.directory, base_dir)
                        if abs_dir is not None and abs_dir.is_dir():
                            vdir, count = stage.stage_directory_tree(
                                abs_dir, "caches", "cache", file_filter=_allow_gn_bake_file
                            )
                            if vdir and count > 0:
                                bake.directory = blender_relative_path(vdir, from_blend_vpath)
                        else:
                            preflight.add_missing(
                                f"GN_NODE_BAKE:{obj.name}.{mod.name}:{bake.directory}"
                            )

            elif mod.type == "FLUID" and getattr(mod, "fluid_type", "") == "DOMAIN":
                ds = getattr(mod, "domain_settings", None)
                if ds is None:
                    continue
                cache_dir = getattr(ds, "cache_directory", "")
                if not cache_dir:
                    continue
                abs_dir = resolve_blender_path(cache_dir, base_dir)
                if abs_dir is not None and abs_dir.is_dir():
                    vdir, count = stage.stage_directory_tree(abs_dir, "caches", "cache")
                    if vdir and count > 0:
                        ds.cache_directory = blender_relative_path(vdir, from_blend_vpath)
                elif getattr(ds, "has_cache_baked_any", False):
                    preflight.add_missing(f"FLUID_CACHE:{obj.name}.{mod.name}:{cache_dir}")

    # PointCache (`blendcache_*` externalization)
    staged_default_blendcache_vdir: Optional[str] = None
    for label, pc in _iter_point_caches():
        if getattr(pc, "use_external", False) and getattr(pc, "filepath", ""):
            abs_dir = resolve_blender_path(pc.filepath, base_dir)
            if abs_dir is not None and abs_dir.is_dir():
                vdir, count = stage.stage_directory_tree(abs_dir, "caches", "cache")
                if vdir and count > 0:
                    pc.filepath = blender_relative_path(vdir, from_blend_vpath)
            else:
                preflight.add_missing(f"POINTCACHE:{label}:{pc.filepath}")
        elif getattr(pc, "use_disk_cache", False):
            if default_blendcache_dir is not None and default_blendcache_dir.is_dir():
                if staged_default_blendcache_vdir is None:
                    vdir, count = stage.stage_directory_tree(
                        default_blendcache_dir, "caches", "cache"
                    )
                    if vdir and count > 0:
                        staged_default_blendcache_vdir = vdir
                if staged_default_blendcache_vdir is not None:
                    pc.use_external = True
                    pc.filepath = blender_relative_path(
                        staged_default_blendcache_vdir, from_blend_vpath
                    )


def _trace_category8_fonts(
    base_dir: Optional[Path],
    from_blend_vpath: str,
    stage: BlobStage,
    preflight: PreflightState,
    skip_names: set[str],
) -> None:
    for font in list(bpy.data.fonts):
        if font.library is not None or font.name in skip_names:
            continue
        raw_fp = (font.filepath or "").strip()
        if not raw_fp or raw_fp == "<builtin>":
            continue
        if font.packed_file is not None:
            continue
        abs_path = resolve_blender_path(raw_fp, base_dir)
        if abs_path is None or not abs_path.is_file():
            preflight.add_missing(f"FONT:{font.name}:{raw_fp}")
            continue
        vpath = stage.stage_single_asset(abs_path, "fonts", "font")
        font.filepath = blender_relative_path(vpath, from_blend_vpath)


def _iter_local_shader_node_trees() -> list[bpy.types.NodeTree]:
    trees: list[bpy.types.NodeTree] = []
    seen: set[int] = set()

    def add_tree(nt: Optional[bpy.types.NodeTree]) -> None:
        if nt is None:
            return
        key = nt.as_pointer()
        if key in seen:
            return
        seen.add(key)
        trees.append(nt)
        for node in nt.nodes:
            if node.type == "GROUP" and getattr(node, "node_tree", None) is not None:
                if node.node_tree.library is None:
                    add_tree(node.node_tree)

    for mat in list(bpy.data.materials):
        if mat.library is None:
            add_tree(getattr(mat, "node_tree", None))
    for light in list(bpy.data.lights):
        if light.library is None:
            add_tree(getattr(light, "node_tree", None))
    for world in list(bpy.data.worlds):
        if world.library is None:
            add_tree(getattr(world, "node_tree", None))
    for ng in list(bpy.data.node_groups):
        if ng.library is None and getattr(ng, "type", "") == "SHADER":
            add_tree(ng)
    return trees


def _collect_osl_with_includes(osl_file: Path) -> list[Path]:
    """Collect an .osl file plus any local `#include "..."` header files."""
    collected: dict[Path, None] = {}
    queue: list[Path] = [osl_file.resolve()]
    while queue:
        current = queue.pop(0)
        if current in collected or not current.is_file():
            continue
        collected[current] = None
        text = current.read_text(encoding="utf-8", errors="ignore")
        for match in _OSL_INCLUDE_RE.finditer(text):
            inc = (current.parent / match.group(1)).resolve()
            if inc.is_file() and inc not in collected:
                queue.append(inc)
    return list(collected.keys())


def _trace_category9_ies_osl_audio(
    base_dir: Optional[Path],
    from_blend_vpath: str,
    stage: BlobStage,
    preflight: PreflightState,
    skip_sound_names: set[str],
) -> None:
    # IES light profiles & OSL shader scripts across all local shader node trees
    for nt in _iter_local_shader_node_trees():
        for node in list(nt.nodes):
            if node.type == "TEX_IES":
                if getattr(node, "mode", "") == "EXTERNAL" and getattr(node, "filepath", ""):
                    abs_path = resolve_blender_path(node.filepath, base_dir)
                    if abs_path is None or not abs_path.is_file():
                        preflight.add_missing(f"IES:{nt.name}.{node.name}:{node.filepath}")
                        continue
                    vpath = stage.stage_single_asset(abs_path, "ies", "ies")
                    node.filepath = blender_relative_path(vpath, from_blend_vpath)

            elif node.type == "SCRIPT":
                preflight.requires_osl = True
                if getattr(node, "mode", "") == "EXTERNAL" and getattr(node, "filepath", ""):
                    abs_path = resolve_blender_path(node.filepath, base_dir)
                    if abs_path is None or not abs_path.is_file():
                        preflight.add_missing(f"OSL:{nt.name}.{node.name}:{node.filepath}")
                        continue
                    osl_files = _collect_osl_with_includes(abs_path)
                    if len(osl_files) == 1:
                        vpath = stage.stage_single_asset(abs_path, "osl", "osl")
                        node.filepath = blender_relative_path(vpath, from_blend_vpath)
                    else:
                        hashed = [(p, *stage.stage_file(p)) for p in sorted(osl_files)]
                        group_hash = hashlib.sha256(
                            "|".join(f"{p.name}:{sha}" for p, sha, _, _ in hashed).encode("utf-8")
                        ).hexdigest()[:16]
                        common = Path(os.path.commonpath([str(p.parent) for p, _, _, _ in hashed]))
                        root_vp = ""
                        for p, sha, size, blob in hashed:
                            rel = p.relative_to(common)
                            segs = [sanitize_segment(s, fallback="osl") for s in rel.parts[:-1]]
                            segs.append(sanitize_filename(rel.parts[-1], fallback="shader.osl"))
                            vp = sanitize_virtual_path(posixpath.join("cas", "osl", group_hash, *segs))
                            stage.register_entry(vp, sha, size, "osl", blob, exact=True)
                            if p == abs_path.resolve():
                                root_vp = vp
                        if root_vp:
                            node.filepath = blender_relative_path(root_vp, from_blend_vpath)

    # Audio (bpy.data.sounds)
    for snd in list(bpy.data.sounds):
        if snd.library is not None or snd.name in skip_sound_names:
            continue
        if snd.packed_file is not None:
            continue
        if not snd.filepath:
            continue
        abs_path = resolve_blender_path(snd.filepath, base_dir)
        if abs_path is None or not abs_path.is_file():
            preflight.add_missing(f"AUDIO:{snd.name}:{snd.filepath}")
            continue
        vpath = stage.stage_single_asset(abs_path, "audio", "audio")
        snd.filepath = blender_relative_path(vpath, from_blend_vpath)


def _get_scene_compositor_trees(scene: bpy.types.Scene) -> list[bpy.types.NodeTree]:
    roots: list[Optional[bpy.types.NodeTree]] = [
        getattr(scene, "node_tree", None),
        getattr(scene, "compositing_node_group", None),
    ]
    for fx in getattr(scene, "compositor_effects", ()):
        roots.append(getattr(fx, "node_group", None))
    trees: list[bpy.types.NodeTree] = []
    seen: set[int] = set()
    while roots:
        tree = roots.pop(0)
        if tree is None:
            continue
        ptr = tree.as_pointer()
        if ptr in seen:
            continue
        seen.add(ptr)
        trees.append(tree)
        for node in tree.nodes:
            if node.type == "GROUP" and getattr(node, "node_tree", None) is not None:
                roots.append(node.node_tree)
    return trees


def _inspect_preflight_flags(preflight: PreflightState) -> None:
    for scene in list(bpy.data.scenes):
        if scene.library is not None:
            continue

        # Cycles OSL shading system check
        cycles = getattr(scene, "cycles", None)
        if cycles is not None and getattr(cycles, "shading_system", "") == "OSL":
            preflight.requires_osl = True

        # Blender 5.2+ texture cache check
        if getattr(scene.render, "use_texture_cache", False):
            preflight.uses_texture_cache = True

        # ViewLayer Cryptomatte checks
        for vl in list(scene.view_layers):
            if (
                getattr(vl, "use_pass_cryptomatte_object", False)
                or getattr(vl, "use_pass_cryptomatte_material", False)
                or getattr(vl, "use_pass_cryptomatte_asset", False)
            ):
                preflight.has_cryptomatte = True

        # Compositor presence & Cryptomatte compositor nodes (Blender 4.2-5.3+ compatible)
        comp_trees = _get_scene_compositor_trees(scene)
        if getattr(scene.render, "use_compositing", False) and comp_trees:
            preflight.has_compositor = True
        for tree in comp_trees:
            for node in tree.nodes:
                if node.type in ("CRYPTOMATTE", "CRYPTOMATTE_V2"):
                    preflight.has_cryptomatte = True


def _discover_library_dag(
    root_key: str,
    root_open_path: Path,
    root_source_dir: Optional[Path],
    preflight: PreflightState,
) -> tuple[dict[str, list[str]], dict[str, Path], dict[str, Optional[Path]]]:
    """Build the complete linked-.blend dependency DAG via BFS without mutating any source files."""
    adjacency: dict[str, list[str]] = {}
    open_paths: dict[str, Path] = {root_key: root_open_path}
    source_dirs: dict[str, Optional[Path]] = {root_key: root_source_dir}
    visited: set[str] = set()
    queue: list[str] = [root_key]

    while queue:
        node_key = queue.pop(0)
        if node_key in visited:
            continue
        visited.add(node_key)
        adjacency[node_key] = []

        open_p = open_paths[node_key]
        src_dir = source_dirs[node_key]
        res = bpy.ops.wm.open_mainfile(filepath=str(open_p), load_ui=False, use_scripts=False)
        if "FINISHED" not in res:
            preflight.add_missing(f"BLEND_OPEN_FAILED:{open_p}")
            continue

        for lib in list(bpy.data.libraries):
            # Only trace direct library links from this .blend; transitive links
            # are traced when we open the child library itself.
            if lib.library is not None:
                continue
            child_path = resolve_blender_path(lib.filepath, src_dir)
            if child_path is None or not child_path.is_file():
                preflight.add_missing(f"LIBRARY:{lib.name}:{lib.filepath}")
                continue
            child_key = str(child_path.resolve())
            if child_key not in adjacency[node_key]:
                adjacency[node_key].append(child_key)
            if child_key not in open_paths:
                open_paths[child_key] = child_path.resolve()
                source_dirs[child_key] = child_path.resolve().parent
            if child_key not in visited:
                queue.append(child_key)

    return adjacency, open_paths, source_dirs


def topological_sort_bottom_up(
    root_key: str,
    adjacency: dict[str, list[str]],
) -> tuple[list[str], list[dict[str, str]], set[str]]:
    """Return bottom-up order (leaves -> mid -> root), detected cycles, and cyclic node keys."""
    WHITE, GRAY, BLACK = 0, 1, 2
    color: dict[str, int] = {k: WHITE for k in adjacency}
    order: list[str] = []
    cycles: list[dict[str, str]] = []
    cyclic_nodes: set[str] = set()
    stack: list[str] = []

    def dfs(u: str) -> None:
        color[u] = GRAY
        stack.append(u)
        for v in adjacency.get(u, ()):
            st = color.get(v, WHITE)
            if st == WHITE:
                dfs(v)
            elif st == GRAY:
                cycles.append({"from": u, "to": v})
                if v in stack:
                    for item in stack[stack.index(v) :]:
                        cyclic_nodes.add(item)
                else:
                    cyclic_nodes.add(u)
                    cyclic_nodes.add(v)
        stack.pop()
        color[u] = BLACK
        order.append(u)

    dfs(root_key)
    for k in sorted(adjacency):
        if color[k] == WHITE:
            dfs(k)
    return order, cycles, cyclic_nodes


def trace_blend_file(
    blend_path: Optional[Path | str],
    output_dir: Path | str,
    *,
    source_dir: Optional[Path | str] = None,
    source_stem: Optional[str] = None,
    smart_unpack: bool = False,
    smart_unpack_min_bytes: int = DEFAULT_SMART_UNPACK_MIN_BYTES,
    ocio_config: Optional[str | Path] = None,
    dirty_map: Optional[dict[str, dict[str, Any]]] = None,
    already_snapshot: bool = False,
    allow_missing: bool = False,
) -> dict[str, Any]:
    """Execute the full 4-step Pre-Open CAS Closure on an isolated snapshot copy.

    Never modifies the original source .blend or any source library on disk.
    """
    out_root = Path(output_dir).resolve()
    out_root.mkdir(parents=True, exist_ok=True)
    work_dir = Path(tempfile.mkdtemp(prefix="rf_trace_work_", dir=str(out_root)))

    try:
        stage = BlobStage(out_root)
        preflight = PreflightState()
        dirty_images_map: dict[str, dict[str, Any]] = dict(dirty_map or {})

        # Step 1: Open input (if provided) and take safe snapshot copy(copy=True, relative_remap=False).
        if blend_path is not None:
            input_blend = Path(blend_path).expanduser().resolve()
            if not input_blend.is_file():
                raise FileNotFoundError(f"source .blend not found: {input_blend}")
            orig_source_dir = (
                Path(source_dir).expanduser().resolve()
                if source_dir
                else input_blend.parent
            )
            orig_stem = source_stem or input_blend.stem
            if already_snapshot:
                snapshot_main = input_blend
            else:
                res = bpy.ops.wm.open_mainfile(
                    filepath=str(input_blend), load_ui=False, use_scripts=False
                )
                if "FINISHED" not in res:
                    raise RuntimeError(f"failed to open {input_blend}")
                # Extract any dirty images if present in memory.
                if not dirty_images_map:
                    dirty_images_map.update(extract_dirty_images(work_dir / "dirty"))
                snapshot_main = create_safe_snapshot(work_dir / "snapshot" / "main_snapshot.blend")
            root_key = str(input_blend)
        else:
            # Operate on currently loaded session by snapshotting it safely first.
            cur_fp = bpy.data.filepath
            orig_source_dir = (
                Path(source_dir).expanduser().resolve()
                if source_dir
                else (Path(cur_fp).resolve().parent if cur_fp else None)
            )
            orig_stem = Path(cur_fp).stem if cur_fp else "untitled"
            dirty_images_map.update(extract_dirty_images(work_dir / "dirty"))
            snapshot_main = create_safe_snapshot(work_dir / "snapshot" / "main_snapshot.blend")
            root_key = str(Path(cur_fp).resolve()) if cur_fp else "__current_blend__"

        # Step 2a: Discover full linked-.blend DAG & compute bottom-up topological order.
        adjacency, open_paths, source_dirs = _discover_library_dag(
            root_key, snapshot_main, orig_source_dir, preflight
        )
        topo_order, cycles, cyclic_nodes = topological_sort_bottom_up(root_key, adjacency)
        preflight.library_cycles = cycles
        preflight.dag_order = topo_order
        if cycles:
            preflight.add_warning(
                f"Detected {len(cycles)} linked .blend library cycle(s); handled gracefully without infinite recursion"
            )

        # Pre-assign virtual paths for any linked libraries participating in a cycle.
        rewritten_lib_vpath: dict[str, str] = {}
        for node_key in sorted(cyclic_nodes):
            if node_key == root_key:
                rewritten_lib_vpath[root_key] = "main.blend"
                continue
            p = open_paths[node_key]
            key_hash = hashlib.sha256(node_key.encode("utf-8")).hexdigest()[:16]
            pre_vp = build_cas_vpath("libs", key_hash, p.name)
            rewritten_lib_vpath[node_key] = pre_vp

        rewritten_dir = work_dir / "rewritten"
        rewritten_dir.mkdir(parents=True, exist_ok=True)

        # Step 2b: Bottom-up rewrite pass (leaf libs -> mid libs -> main.blend).
        for idx, node_key in enumerate(topo_order):
            is_root = node_key == root_key
            open_p = open_paths[node_key]
            node_src_dir = source_dirs[node_key]
            node_stem = orig_stem if is_root else open_p.stem
            from_blend_vpath = "main.blend" if is_root else "cas/libs/_placeholder.blend"

            res = bpy.ops.wm.open_mainfile(
                filepath=str(open_p), load_ui=False, use_scripts=False
            )
            if "FINISHED" not in res:
                raise RuntimeError(f"failed to reopen {open_p} during rewrite pass")

            # Optional Smart Unpack-to-CAS (strictly on this isolated snapshot copy)
            # An unrelated linked library may use the same image name as the root.
            local_dirty = dirty_images_map if is_root else {}
            skip_images: set[str] = set()
            skip_sounds: set[str] = set()
            skip_fonts: set[str] = set()
            if smart_unpack:
                unpack_rep = smart_unpack_to_cas(
                    stage.stage_bytes,
                    stage.allocator,
                    from_blend_vpath=from_blend_vpath,
                    min_bytes=smart_unpack_min_bytes,
                    skip_images=set(local_dirty),
                    isolated_snapshot_confirmed=True,
                )
                skip_images = unpack_rep.unpacked_images
                skip_sounds = unpack_rep.unpacked_sounds
                skip_fonts = unpack_rep.unpacked_fonts
                for ua in unpack_rep.assets:
                    stage.register_entry(
                        ua.virtual_path,
                        ua.sha256,
                        ua.size_bytes,
                        ua.category,
                        ua.staged_blob_path,
                        exact=True,
                    )
                    preflight.unpacked_assets.append(
                        {
                            "datablock_type": ua.datablock_type,
                            "datablock_name": ua.datablock_name,
                            "virtual_path": ua.virtual_path,
                            "sha256": ua.sha256,
                            "size_bytes": ua.size_bytes,
                            "category": ua.category,
                        }
                    )
                for note in unpack_rep.notes:
                    preflight.add_note(note)

            # Trace Categories 1, 2, 3, 4, 5, 8, 9 for local datablocks
            _trace_category1_images(
                node_src_dir,
                from_blend_vpath,
                stage,
                preflight,
                local_dirty,
                skip_images,
            )
            _trace_category2_movieclips_and_vse(
                node_src_dir, from_blend_vpath, stage, preflight
            )
            _trace_category3_volumes(node_src_dir, from_blend_vpath, stage, preflight)
            _trace_category4_alembic_and_usd(node_src_dir, from_blend_vpath, stage, preflight)
            _trace_category5_bakes_fluid_pointcache(
                node_src_dir, node_stem, from_blend_vpath, stage, preflight
            )
            _trace_category8_fonts(
                node_src_dir, from_blend_vpath, stage, preflight, skip_fonts
            )
            _trace_category9_ies_osl_audio(
                node_src_dir, from_blend_vpath, stage, preflight, skip_sounds
            )

            # Inspect Pre-Flight flags across every blend in the DAG
            _inspect_preflight_flags(preflight)

            # Rewrite direct linked library filepaths preserving ID.name and Library Overrides!
            for lib in list(bpy.data.libraries):
                if lib.library is not None:
                    continue
                child_path = resolve_blender_path(lib.filepath, node_src_dir)
                if child_path is None:
                    continue
                child_key = str(child_path.resolve())
                child_vp = rewritten_lib_vpath.get(child_key)
                if child_vp is not None:
                    lib.filepath = blender_relative_path(child_vp, from_blend_vpath)

            # Save rewritten .blend cleanly into temporary staging (NEVER touching original source!)
            tmp_out_blend = rewritten_dir / f"{idx:04d}_{sanitize_filename(open_p.name, fallback='scene.blend')}"
            save_res = bpy.ops.wm.save_as_mainfile(
                filepath=str(tmp_out_blend),
                copy=True,
                relative_remap=False,
                compress=False,
            )
            if "FINISHED" not in save_res:
                raise RuntimeError(f"failed to save rewritten blend {tmp_out_blend}")

            sha, size, blob = stage.stage_file(tmp_out_blend)
            if is_root:
                stage.register_entry("main.blend", sha, size, "blend", blob, exact=True)
            else:
                if node_key in rewritten_lib_vpath:
                    lib_vp = rewritten_lib_vpath[node_key]
                    lib_vp = stage.register_entry(
                        lib_vp, sha, size, "linked_blend", blob, exact=True
                    )
                else:
                    preferred = build_cas_vpath("libs", sha, open_p.name)
                    lib_vp = stage.register_entry(
                        preferred, sha, size, "linked_blend", blob, exact=False
                    )
                rewritten_lib_vpath[node_key] = lib_vp

        # Step 2c: Category 7 — Custom $OCIO config closure
        # Blender can populate OCIO itself, even with --factory-startup.
        # Workers already have the matching runtime's bundled config and LUTs.
        env_ocio = os.environ.get("OCIO", "")
        bundled = Path(bpy.utils.system_resource("DATAFILES")) / "colormanagement" / "config.ocio"
        if env_ocio and Path(env_ocio).resolve() == bundled.resolve():
            env_ocio = ""
        ocio_res = trace_ocio_config(work_dir / "ocio", explicit_config_path=ocio_config,
                                     env_ocio=env_ocio)
        for note in ocio_res.notes:
            preflight.add_note(note)
        for miss in ocio_res.missing_files:
            preflight.add_missing(miss)
        for item in ocio_res.files:
            sha, size, blob = stage.stage_file(item.local_path)
            stage.register_entry(item.virtual_path, sha, size, item.category, blob, exact=True)

        # Step 3: Blender 5.2+ texture cache note + Pre-Flight notes + Wave-0 validation
        tx_note = (
            f"Blender 5.2+ texture cache (blender_tx/*.tx) routed to worker writable {TX_CACHE_DIR_NAME} directory"
            + (" (scene use_texture_cache=True)" if preflight.uses_texture_cache else "")
        )
        preflight.add_note(tx_note)
        if preflight.detected_blender_tx_dirs:
            preflight.add_note(
                f"Skipped {len(preflight.detected_blender_tx_dirs)} derived blender_tx/ cache dir(s) from CAS upload"
            )
        if preflight.has_cryptomatte:
            preflight.add_note(
                "Cryptomatte pass active: preserve linear 32-bit EXR subimages during sample-range merge"
            )
        if preflight.requires_osl:
            preflight.add_note(
                "OSL shader active (requires_osl=True): restrict scheduling to OSL-capable workers (exclude Apple Metal)"
            )
        if preflight.dirty_images_extracted:
            preflight.add_note(
                f"Extracted {len(preflight.dirty_images_extracted)} dirty unsaved image(s) before snapshot closure"
            )
        for warn in preflight.warnings:
            preflight.add_note("WARNING: " + warn)
        for miss in preflight.missing_files:
            preflight.add_note("MISSING: " + miss)

        missing = sorted({note.strip().split(":", 1)[1].strip() for note in preflight.notes
                          if note.strip().upper().startswith("MISSING:")})
        if missing and not allow_missing:
            return {
                "ok": False,
                "error_code": "INCOMPLETE_CLOSURE",
                "error": "Missing asset dependencies",
                "missing_assets": missing,
            }

        entries = stage.manifest_entries()
        # Validate zero cross-OS case-insensitive collisions across all manifest entries.
        check_case_collisions([e["virtual_path"] for e in entries])

        blender_ver = ".".join(str(x) for x in bpy.app.version[:3])
        manifest: dict[str, Any] = {
            "schema_version": 1,
            "main_blend_path": "main.blend",
            "blender_version": blender_ver,
            "entries": entries,
        }
        if ocio_res.ocio_config_vpath:
            manifest["ocio_config_path"] = ocio_res.ocio_config_vpath
        if preflight.notes:
            manifest["preflight_notes"] = list(preflight.notes)

        validate_manifest(manifest)

        # Step 4: Integrity verification of every staged CAS blob against manifest SHA-256 & size.
        stage.verify_integrity()

        # Use one byte string for the CAS object, on-disk manifest and signature.
        manifest_bytes = canonical_manifest_bytes(manifest)
        manifest_hash = sha256_bytes(manifest_bytes)
        manifest_path = out_root / "manifest.json"
        fd, tmp_m = tempfile.mkstemp(prefix=".rf_manifest_", dir=str(out_root))
        try:
            with os.fdopen(fd, "wb") as fh:
                fh.write(manifest_bytes)
            os.replace(tmp_m, manifest_path)
        finally:
            if os.path.exists(tmp_m):
                os.unlink(tmp_m)

        return {
            "ok": True,
            "manifest_path": str(manifest_path),
            "blobs_dir": str(stage.blobs_dir),
            "manifest_hash": manifest_hash,
            "manifest_sha256": manifest_hash,
            "missing_assets": missing,
            "manifest": manifest,
            "files": stage.staged_files_list(),
            "preflight": {
                "has_cryptomatte": preflight.has_cryptomatte,
                "requires_osl": preflight.requires_osl,
                "has_compositor": preflight.has_compositor,
                "uses_texture_cache": preflight.uses_texture_cache,
                "texture_cache_dir": TX_CACHE_DIR_NAME,
                "detected_blender_tx_dirs": preflight.detected_blender_tx_dirs,
                "missing_files": preflight.missing_files,
                "warnings": preflight.warnings,
                "dirty_images_extracted": preflight.dirty_images_extracted,
                "unpacked_assets": preflight.unpacked_assets,
                "library_cycles": preflight.library_cycles,
                "dag_order": preflight.dag_order,
            },
        }
    finally:
        shutil.rmtree(work_dir, ignore_errors=True)


def trace_current_blend(
    output_dir: Path | str,
    *,
    smart_unpack: bool = False,
    smart_unpack_min_bytes: int = DEFAULT_SMART_UNPACK_MIN_BYTES,
    ocio_config: Optional[str | Path] = None,
    in_process: bool = False,
    blender_binary: Optional[str] = None,
    background_runner=None,
) -> dict[str, Any] | Generator[None, None, dict[str, Any]]:
    """Snapshot the currently open Blender scene safely (never mutating it) and run full CAS closure.

    When `in_process=False` (default for interactive Blender GUI sessions), spawns an
    isolated `--background --factory-startup --disable-autoexec` Blender subprocess on
    the snapshot copy so the artist's open scene remains 100% untouched.
    The Extension may supply a cooperative subprocess runner. In that case the
    returned generator owns the snapshot through completion or cancellation.
    """
    steps = _trace_steps(output_dir, smart_unpack, smart_unpack_min_bytes, ocio_config,
                         in_process, blender_binary, background_runner)
    if background_runner is not None:
        return steps
    # Without a timer runner the operation is synchronous.
    try:
        next(steps)
    except StopIteration as done:
        return done.value
    raise RuntimeError("Unexpected yield during synchronous asset tracing")


def _trace_steps(output_dir, smart_unpack, smart_unpack_min_bytes, ocio_config,
                 in_process, blender_binary, background_runner):
    out_root = Path(output_dir).resolve()
    out_root.mkdir(parents=True, exist_ok=True)
    snap_work = Path(tempfile.mkdtemp(prefix="rf_live_snap_", dir=str(out_root)))

    try:
        cur_fp = bpy.data.filepath
        orig_source_dir = Path(cur_fp).resolve().parent if cur_fp else None
        orig_source_stem = Path(cur_fp).stem if cur_fp else None
        dirty_map = extract_dirty_images(snap_work / "dirty")
        snapshot_blend = create_safe_snapshot(snap_work / "main_snapshot.blend")

        if in_process:
            return trace_blend_file(
                snapshot_blend,
                out_root,
                source_dir=orig_source_dir,
                source_stem=orig_source_stem,
                smart_unpack=smart_unpack,
                smart_unpack_min_bytes=smart_unpack_min_bytes,
                ocio_config=ocio_config,
                dirty_map=dirty_map,
                already_snapshot=True,
            )

        dirty_json = snap_work / "dirty_map.json"
        dirty_json.write_text(json.dumps(dirty_map, indent=2), encoding="utf-8")
        report_json = snap_work / "trace_report.json"

        exe = blender_binary or bpy.app.binary_path
        cmd = [
            exe,
            "--background",
            "--factory-startup",
            "--disable-autoexec",
            "--python-exit-code",
            "1",
            "--python",
            str(Path(__file__).resolve()),
            "--",
            "--blend",
            str(snapshot_blend),
            "--output-dir",
            str(out_root),
            "--dirty-map",
            str(dirty_json),
            "--json-out",
            str(report_json),
            "--already-snapshot",
        ]
        if orig_source_dir is not None:
            cmd.extend(["--source-dir", str(orig_source_dir)])
        if orig_source_stem:
            cmd.extend(["--source-stem", orig_source_stem])
        if smart_unpack:
            cmd.append("--smart-unpack")
            cmd.extend(["--smart-unpack-min-bytes", str(smart_unpack_min_bytes)])
        if ocio_config:
            cmd.extend(["--ocio-config", str(ocio_config)])

        env = {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")}
        try:
            if background_runner is not None:
                yield from background_runner(cmd, env)
                return json.loads(report_json.read_text(encoding="utf-8"))
            proc = subprocess.run(
                cmd,
                env=env,
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
                text=True,
                timeout=300,
            )
            if proc.returncode != 0:
                raise RuntimeError(
                    f"background asset_tracer subprocess failed (exit {proc.returncode}):\n{proc.stdout}"
                )
        except RuntimeError:
            # Both runners signal non-zero exits. Preserve structured failures
            # for the extension without accepting success from a failed child.
            if report_json.is_file():
                report = json.loads(report_json.read_text(encoding="utf-8"))
                if report.get("ok") is False:
                    return report
            raise
        if report_json.is_file():
            return json.loads(report_json.read_text(encoding="utf-8"))
        for line in proc.stdout.splitlines():
            if line.startswith(TRACE_JSON_MARKER):
                return json.loads(line[len(TRACE_JSON_MARKER) :])
        raise RuntimeError(f"asset_tracer did not emit {TRACE_JSON_MARKER}:\n{proc.stdout}")
    finally:
        shutil.rmtree(snap_work, ignore_errors=True)


def materialize_sandbox_from_blobs(
    manifest_path: Path | str,
    blobs_dir: Path | str,
    sandbox_dir: Path | str,
) -> tuple[Path, Optional[Path]]:
    """Materialize a hermetic sandbox strictly from manifest.json + staged CAS blobs.

    Mirrors Go's internal/cas/sandbox.go MaterializeSandbox behavior, creating the
    writable `.rayflock_tx` directory and verifying every materialized blob's SHA-256.
    """
    manifest = json.loads(Path(manifest_path).read_text(encoding="utf-8"))
    validate_manifest(manifest)

    blobs_root = Path(blobs_dir).resolve()
    sandbox_root = Path(sandbox_dir).resolve()
    sandbox_root.mkdir(parents=True, exist_ok=True)
    (sandbox_root / TX_CACHE_DIR_NAME).mkdir(parents=True, exist_ok=True)

    for entry in manifest["entries"]:
        vp = sanitize_virtual_path(entry["virtual_path"])
        sha = entry["sha256"]
        size = entry["size_bytes"]
        src_blob = blobs_root / sha[:2] / sha
        if not src_blob.is_file():
            raise FileNotFoundError(f"CAS blob missing for {vp}: {src_blob}")
        actual_sha, actual_size = sha256_file_and_size(src_blob)
        if actual_sha != sha or actual_size != size:
            raise RuntimeError(f"CAS blob corruption for {vp}: {actual_sha} != {sha}")

        dst_path = (sandbox_root / Path(*vp.split("/"))).resolve()
        if not dst_path.is_relative_to(sandbox_root):
            raise RuntimeError(f"sandbox escape detected for {vp}")
        dst_path.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(src_blob, dst_path)

    main_vp = sanitize_virtual_path(manifest["main_blend_path"])
    main_blend = sandbox_root / Path(*main_vp.split("/"))
    ocio_vp = manifest.get("ocio_config_path")
    ocio_abs = (
        sandbox_root / Path(*sanitize_virtual_path(ocio_vp).split("/")) if ocio_vp else None
    )
    return main_blend, ocio_abs


def _parse_cli_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="RayFlock 9-Category Pre-Open CAS Asset Tracer")
    parser.add_argument("--blend", default=None, help="Path to source .blend file")
    parser.add_argument("--output-dir", required=True, help="Directory for manifest.json and blobs/")
    parser.add_argument("--source-dir", default=None, help="Original source directory for // relative links")
    parser.add_argument("--source-stem", default=None, help="Original .blend stem for blendcache_<stem> lookup")
    parser.add_argument("--smart-unpack", action="store_true", help="Enable Smart Unpack-to-CAS")
    parser.add_argument(
        "--smart-unpack-min-bytes",
        type=int,
        default=DEFAULT_SMART_UNPACK_MIN_BYTES,
        help="Minimum packed byte size for Smart Unpack-to-CAS (default 1 MiB)",
    )
    parser.add_argument("--ocio-config", default=None, help="Explicit custom config.ocio path")
    parser.add_argument("--dirty-map", default=None, help="JSON map of Step-1 extracted dirty images")
    parser.add_argument("--json-out", default=None, help="Optional file path to write JSON result")
    parser.add_argument("--allow-missing", action="store_true",
                        help="Diagnostic only: write an incomplete manifest for inspection")
    parser.add_argument("--already-snapshot", action="store_true", help=argparse.SUPPRESS)
    return parser.parse_args(argv)


def main(argv: Optional[list[str]] = None) -> int:
    if argv is None:
        raw = sys.argv
        argv = raw[raw.index("--") + 1 :] if "--" in raw else []
    args = _parse_cli_args(argv)

    dirty_map: Optional[dict[str, dict[str, Any]]] = None
    if args.dirty_map:
        dirty_map = json.loads(Path(args.dirty_map).read_text(encoding="utf-8"))

    try:
        report = trace_blend_file(
            args.blend,
            args.output_dir,
            source_dir=args.source_dir,
            source_stem=args.source_stem,
            smart_unpack=args.smart_unpack,
            smart_unpack_min_bytes=args.smart_unpack_min_bytes,
            ocio_config=args.ocio_config,
            dirty_map=dirty_map,
            already_snapshot=args.already_snapshot,
            allow_missing=args.allow_missing,
        )
    except Exception as exc:
        import traceback

        traceback.print_exc()
        print(
            TRACE_JSON_MARKER + json.dumps({"ok": False, "error": str(exc)}),
            flush=True,
        )
        return 1

    if args.json_out:
        Path(args.json_out).write_text(json.dumps(report, indent=2), encoding="utf-8")

    print(TRACE_JSON_MARKER + json.dumps(report), flush=True)
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    sys.exit(main())
