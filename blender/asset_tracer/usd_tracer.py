# SPDX-License-Identifier: GPL-3.0-or-later
"""Alembic (.abc) and USD (.usd/.usda/.usdc/.usdz) recursive dependency resolver.

Uses Blender's bundled pxr.UsdUtils.ComputeAllDependencies when available,
with a clean pure-Python fallback layer/asset scanner when pxr is unavailable.
"""

from __future__ import annotations

from dataclasses import dataclass, field
import hashlib
import os
from pathlib import Path
import posixpath
import re
from typing import Optional

from .path_utils import (
    check_case_collisions,
    sanitize_filename,
    sanitize_segment,
    sanitize_virtual_path,
    sha256_file_and_size,
)

USD_EXTENSIONS = frozenset({".usd", ".usda", ".usdc", ".usdz"})
ALEMBIC_EXTENSIONS = frozenset({".abc"})

_USD_ASSET_PATH_RE = re.compile(r"@([^@\r\n\x00]{1,512})@")
_UDIM_DIGIT_RE = re.compile(r"^[1-9][0-9]{3}$")
_FRAME_NUM_RE = re.compile(r"^(.*?)(\d{2,8})(\.[^.]+)$")


@dataclass
class ExternalAssetFile:
    virtual_path: str
    local_path: Path
    sha256: str
    size_bytes: int
    category: str


@dataclass
class USDTraceResult:
    root_source_path: Path
    root_vpath: str = ""
    files: list[ExternalAssetFile] = field(default_factory=list)
    missing_files: list[str] = field(default_factory=list)
    used_pxr: bool = False
    notes: list[str] = field(default_factory=list)


@dataclass
class AlembicTraceResult:
    root_source_path: Path
    root_vpath: str = ""
    files: list[ExternalAssetFile] = field(default_factory=list)
    missing_files: list[str] = field(default_factory=list)
    is_sequence: bool = False


def _strip_package_brackets(raw_path: str) -> str:
    """For USDZ package paths like 'foo.usdz[sub/tex.png]', return the outer .usdz file."""
    if "[" in raw_path and raw_path.endswith("]"):
        outer = raw_path.split("[", 1)[0]
        if outer:
            return outer
    return raw_path


def _expand_udim_pattern(pattern_path: Path) -> list[Path]:
    """Expand a <UDIM> template path to all existing 4-digit tile files on disk."""
    raw = str(pattern_path)
    if "<UDIM>" not in raw:
        return [pattern_path.resolve()] if pattern_path.is_file() else []
    parent = pattern_path.parent
    if not parent.is_dir():
        return []
    name_template = pattern_path.name
    prefix, suffix = name_template.split("<UDIM>", 1)
    found: list[Path] = []
    for entry in sorted(parent.iterdir()):
        if not entry.is_file():
            continue
        name = entry.name
        if name.startswith(prefix) and name.endswith(suffix):
            mid = name[len(prefix) : len(name) - len(suffix) if suffix else len(name)]
            if _UDIM_DIGIT_RE.match(mid):
                found.append(entry.resolve())
    return found


def _compute_deps_via_pxr(root: Path) -> tuple[list[Path], list[str]]:
    from pxr import Sdf, UsdUtils  # type: ignore[import-not-found]

    layers, assets, unresolved = UsdUtils.ComputeAllDependencies(Sdf.AssetPath(str(root)))
    collected: dict[Path, None] = {}
    missing: list[str] = []

    def add_candidate(raw: str) -> None:
        if not raw:
            return
        cleaned = _strip_package_brackets(str(raw))
        p = Path(cleaned)
        if "<UDIM>" in cleaned:
            tiles = _expand_udim_pattern(p)
            if tiles:
                for tile in tiles:
                    collected[tile] = None
            else:
                missing.append(cleaned)
            return
        if p.is_file():
            collected[p.resolve()] = None
        else:
            missing.append(cleaned)

    # Always include root itself.
    if root.is_file():
        collected[root.resolve()] = None

    for layer in layers or ():
        path_str = getattr(layer, "realPath", "") or getattr(layer, "identifier", "")
        if path_str:
            add_candidate(path_str)

    for asset in assets or ():
        add_candidate(str(asset))

    for unres in unresolved or ():
        unres_str = str(unres)
        # Check if unresolved is actually a <UDIM> template relative to root or any discovered layer dir
        if "<UDIM>" in unres_str:
            resolved_any = False
            search_dirs = {root.parent} | {p.parent for p in collected}
            for base in search_dirs:
                cand = Path(unres_str) if Path(unres_str).is_absolute() else (base / unres_str)
                tiles = _expand_udim_pattern(cand)
                if tiles:
                    for tile in tiles:
                        collected[tile] = None
                    resolved_any = True
                    break
            if resolved_any:
                continue
        missing.append(unres_str)

    return list(collected.keys()), missing


def _extract_asset_refs_from_file(layer_path: Path) -> list[str]:
    """Fallback scanner extracting @...@ asset paths from .usda (or printable chunks of .usdc)."""
    ext = layer_path.suffix.lower()
    if ext == ".usdz":
        # USDZ archive is self-contained zip package.
        return []
    raw_bytes = layer_path.read_bytes()
    # Decode with latin-1 so binary .usdc bytes never throw UnicodeDecodeError,
    # and filter strictly to plausible relative/file asset references.
    text = raw_bytes.decode("utf-8", errors="ignore") if ext == ".usda" else raw_bytes.decode("latin-1")
    refs: list[str] = []
    seen: set[str] = set()
    for match in _USD_ASSET_PATH_RE.finditer(text):
        token = match.group(1).strip()
        if not token or token in seen:
            continue
        # Filter noise in binary crates: require a file extension or path separator.
        if "." not in token and "/" not in token and "\\" not in token:
            continue
        if any(ord(c) < 0x20 or ord(c) >= 0x7F for c in token):
            continue
        seen.add(token)
        refs.append(token)
    return refs


def _compute_deps_fallback(root: Path) -> tuple[list[Path], list[str]]:
    collected: dict[Path, None] = {}
    missing: list[str] = []
    visited_layers: set[Path] = set()
    queue: list[Path] = [root.resolve()]

    while queue:
        current = queue.pop(0)
        if not current.is_file():
            missing.append(str(current))
            continue
        collected[current] = None
        if current in visited_layers or current.suffix.lower() not in USD_EXTENSIONS:
            continue
        visited_layers.add(current)

        for raw_ref in _extract_asset_refs_from_file(current):
            norm_ref = _strip_package_brackets(raw_ref).replace("\\", "/")
            if norm_ref.startswith(("http://", "https://", "urn:")):
                continue
            cand = Path(norm_ref) if Path(norm_ref).is_absolute() else (current.parent / norm_ref)
            if "<UDIM>" in norm_ref:
                tiles = _expand_udim_pattern(cand)
                if tiles:
                    for tile in tiles:
                        collected[tile] = None
                else:
                    missing.append(raw_ref)
                continue
            if cand.is_file():
                resolved = cand.resolve()
                collected[resolved] = None
                if resolved.suffix.lower() in USD_EXTENSIONS and resolved not in visited_layers:
                    queue.append(resolved)
            else:
                missing.append(raw_ref)

    return list(collected.keys()), missing


def trace_usd_dependencies(
    root_path: Path | str,
    *,
    force_fallback: bool = False,
) -> USDTraceResult:
    """Recursively collect a USD file's sublayers, references, payloads, and textures.

    Preserves relative directory structure under `cas/usd/<group_hash>/...` so
    relative asset links inside `.usd`/`.usda`/`.usdc` layers continue to resolve
    hermetically inside the Worker sandbox without rewriting binary crate files.
    """
    root = Path(root_path).expanduser().resolve()
    result = USDTraceResult(root_source_path=root)
    if not root.is_file():
        result.missing_files.append(str(root))
        return result

    deps: list[Path] = []
    missing: list[str] = []

    if not force_fallback:
        try:
            deps, missing = _compute_deps_via_pxr(root)
            result.used_pxr = True
        except Exception as exc:
            result.notes.append(f"pxr.UsdUtils unavailable or failed ({exc}); using fallback USD scanner")
            deps, missing = _compute_deps_fallback(root)
            result.used_pxr = False
    else:
        deps, missing = _compute_deps_fallback(root)
        result.used_pxr = False

    # Deduplicate and hash all discovered files.
    unique_paths = sorted(set(deps))
    hashed: list[tuple[Path, str, int]] = []
    hash_input_parts: list[str] = []
    for p in unique_paths:
        sha, size = sha256_file_and_size(p)
        hashed.append((p, sha, size))
        hash_input_parts.append(f"{p.name}:{sha}")

    group_hash = hashlib.sha256("|".join(hash_input_parts).encode("utf-8")).hexdigest()[:16]

    # Compute common ancestor directory to preserve relative paths between USD layers and assets.
    common_root: Optional[Path] = None
    try:
        common_str = os.path.commonpath([str(p.parent) for p, _, _ in hashed])
        common_root = Path(common_str).resolve()
    except ValueError:
        # Different Windows drives; fall back to root.parent with _ext fallback.
        common_root = root.parent.resolve()

    staged: list[ExternalAssetFile] = []
    for p, sha, size in hashed:
        rel_vpath: Optional[str] = None
        if common_root is not None:
            try:
                rel = p.relative_to(common_root)
                segs = [sanitize_segment(s, fallback="usd") for s in rel.parts[:-1]]
                segs.append(sanitize_filename(rel.parts[-1], fallback="asset.usd"))
                rel_vpath = posixpath.join(*segs)
            except ValueError:
                rel_vpath = None

        if rel_vpath is None:
            safe_name = sanitize_filename(p.name, fallback="asset")
            rel_vpath = f"_ext/{sha[:16]}_{safe_name}"

        vpath = sanitize_virtual_path(f"cas/usd/{group_hash}/{rel_vpath}")
        cat = "usd" if p.suffix.lower() in USD_EXTENSIONS else "usd"
        staged.append(
            ExternalAssetFile(
                virtual_path=vpath,
                local_path=p,
                sha256=sha,
                size_bytes=size,
                category=cat,
            )
        )
        if p == root:
            result.root_vpath = vpath

    check_case_collisions([item.virtual_path for item in staged])
    result.files = staged
    result.missing_files = sorted(set(missing))
    return result


def discover_numbered_sequence(first_file: Path) -> list[Path]:
    """Find all frame-numbered sibling files matching first_file's stem/extension pattern."""
    if not first_file.parent.is_dir():
        return [first_file.resolve()] if first_file.is_file() else []
    match = _FRAME_NUM_RE.match(first_file.name)
    if not match:
        return [first_file.resolve()] if first_file.is_file() else []
    prefix, _digits, ext = match.groups()
    pattern = re.compile(rf"^{re.escape(prefix)}\d+{re.escape(ext)}$", re.IGNORECASE)
    siblings = [
        entry.resolve()
        for entry in sorted(first_file.parent.iterdir())
        if entry.is_file() and pattern.match(entry.name)
    ]
    if first_file.is_file() and first_file.resolve() not in siblings:
        siblings.append(first_file.resolve())
    return sorted(set(siblings))


def trace_alembic_dependencies(
    root_path: Path | str,
    *,
    is_sequence: bool = False,
) -> AlembicTraceResult:
    """Resolve an Alembic (.abc) archive or frame-numbered Alembic sequence."""
    root = Path(root_path).expanduser().resolve()
    result = AlembicTraceResult(root_source_path=root, is_sequence=is_sequence)
    if not root.is_file():
        result.missing_files.append(str(root))
        return result

    candidates = discover_numbered_sequence(root) if is_sequence else [root]
    if len(candidates) > 1:
        result.is_sequence = True
        hashed = [(p, *sha256_file_and_size(p)) for p in candidates]
        group_hash = hashlib.sha256(
            "|".join(f"{p.name}:{sha}" for p, sha, _ in hashed).encode("utf-8")
        ).hexdigest()[:16]
        staged: list[ExternalAssetFile] = []
        for p, sha, size in hashed:
            safe_name = sanitize_filename(p.name, fallback="cache.abc")
            vpath = sanitize_virtual_path(f"cas/alembic/{group_hash}/{safe_name}")
            staged.append(
                ExternalAssetFile(
                    virtual_path=vpath,
                    local_path=p,
                    sha256=sha,
                    size_bytes=size,
                    category="alembic",
                )
            )
            if p == root:
                result.root_vpath = vpath
        check_case_collisions([item.virtual_path for item in staged])
        result.files = staged
    else:
        sha, size = sha256_file_and_size(root)
        safe_name = sanitize_filename(root.name, fallback="cache.abc")
        vpath = sanitize_virtual_path(f"cas/alembic/{sha[:16]}_{safe_name}")
        result.root_vpath = vpath
        result.files = [
            ExternalAssetFile(
                virtual_path=vpath,
                local_path=root,
                sha256=sha,
                size_bytes=size,
                category="alembic",
            )
        ]
    return result
