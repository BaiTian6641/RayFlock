# SPDX-License-Identifier: GPL-3.0-or-later
"""Cross-OS virtual path sanitization, SHA-256 hashing, and manifest validation.

Exact Python mirror of Go's internal/protocol/validate.go (SanitizeVirtualPath,
IsValidSHA256Hex, ValidateManifest) and internal/cas/sandbox.go (.rayflock_tx guard).
"""

from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import posixpath
import re
from typing import Any, Iterable

TX_CACHE_DIR_NAME = ".rayflock_tx"
MAX_VIRTUAL_PATH_BYTES = 1024
MAX_MANIFEST_ENTRIES = 100_000
DEFAULT_HASH_CHUNK_SIZE = 65536

VALID_MANIFEST_CATEGORIES = frozenset({
    "blend",
    "linked_blend",
    "image",
    "udim",
    "sequence",
    "vdb",
    "alembic",
    "usd",
    "cache",
    "ocio",
    "font",
    "ies",
    "osl",
    "audio",
})

WINDOWS_RESERVED_NAMES = frozenset({
    "CON",
    "PRN",
    "AUX",
    "NUL",
    "COM1",
    "COM2",
    "COM3",
    "COM4",
    "COM5",
    "COM6",
    "COM7",
    "COM8",
    "COM9",
    "LPT1",
    "LPT2",
    "LPT3",
    "LPT4",
    "LPT5",
    "LPT6",
    "LPT7",
    "LPT8",
    "LPT9",
})

_ILLEGAL_FILENAME_RE = re.compile(r'[\x00-\x1f\x7f/\\:*?"<>|]')


class InvalidVirtualPathError(ValueError):
    """Raised when a virtual path violates RayFlock cross-OS sandbox rules."""


class CaseCollisionError(ValueError):
    """Raised when two virtual paths collide case-insensitively across OSes."""


class ManifestValidationError(ValueError):
    """Raised when a manifest fails Wave-0 protocol.ValidateManifest rules."""


def is_valid_sha256_hex(digest: str) -> bool:
    """Validate a lowercase 64-character hexadecimal SHA-256 digest."""
    if not isinstance(digest, str) or len(digest) != 64:
        return False
    for ch in digest:
        if not (("0" <= ch <= "9") or ("a" <= ch <= "f")):
            return False
    return True


def is_windows_reserved_name(segment: str) -> bool:
    """Return True if segment's base name is a reserved Windows device name."""
    base = segment.split(".", 1)[0]
    return base.upper() in WINDOWS_RESERVED_NAMES


def sanitize_virtual_path(raw: str) -> str:
    """Normalize and strictly validate a sandbox-relative POSIX virtual path.

    Exact Python mirror of Go's protocol.SanitizeVirtualPath:
    rejects empty strings, invalid UTF-8, paths >1024 UTF-8 bytes, control chars,
    NUL bytes, backslashes, absolute/tilde paths, Windows drive letters, colons,
    empty/dot/parent segments, trailing spaces/dots, and Windows reserved device names.
    """
    if not isinstance(raw, str) or not raw:
        raise InvalidVirtualPathError("invalid virtual path: empty or non-string")
    try:
        raw_bytes = raw.encode("utf-8", errors="strict")
    except UnicodeEncodeError as exc:
        raise InvalidVirtualPathError("invalid virtual path: invalid UTF-8") from exc
    if len(raw_bytes) > MAX_VIRTUAL_PATH_BYTES:
        raise InvalidVirtualPathError("invalid virtual path: path exceeds 1024 bytes")
    for b in raw_bytes:
        if b < 0x20 or b == 0x7F or b == 0x5C:  # control chars, DEL, backslash
            raise InvalidVirtualPathError(f"invalid virtual path: illegal character 0x{b:02x}")
    if raw.startswith("/") or raw.startswith("~"):
        raise InvalidVirtualPathError("invalid virtual path: absolute or tilde path forbidden")
    if len(raw) >= 2 and raw[1] == ":":
        raise InvalidVirtualPathError("invalid virtual path: drive-qualified path forbidden")
    if ":" in raw:
        raise InvalidVirtualPathError("invalid virtual path: colon forbidden in virtual path")

    parts = raw.split("/")
    cleaned: list[str] = []
    for seg in parts:
        if seg == "" or seg == ".":
            raise InvalidVirtualPathError(f"invalid virtual path: empty or dot segment in {raw!r}")
        if seg == "..":
            raise InvalidVirtualPathError(f"invalid virtual path: parent traversal in {raw!r}")
        if seg.endswith(" ") or seg.endswith("."):
            raise InvalidVirtualPathError(
                f"invalid virtual path: trailing space or dot in segment {seg!r}"
            )
        if is_windows_reserved_name(seg):
            raise InvalidVirtualPathError(
                f"invalid virtual path: reserved device name {seg!r}"
            )
        cleaned.append(seg)

    out = posixpath.normpath("/".join(cleaned))
    if out == "." or out == ".." or out.startswith("../") or out.startswith("/"):
        raise InvalidVirtualPathError("invalid virtual path: normalized path escapes sandbox")
    return out


def validate_not_reserved_tx_cache(virtual_path: str) -> None:
    """Reject virtual paths colliding with the Worker's writable .rayflock_tx cache."""
    if virtual_path == TX_CACHE_DIR_NAME or virtual_path.startswith(TX_CACHE_DIR_NAME + "/"):
        raise InvalidVirtualPathError(
            f"invalid virtual path: {virtual_path!r} collides with reserved {TX_CACHE_DIR_NAME} directory"
        )


def check_case_collisions(paths: Iterable[str]) -> dict[str, str]:
    """Validate all paths and reject any case-insensitive collision (Windows/macOS safety).

    Returns a mapping of lowercase normalized virtual_path -> original normalized virtual_path.
    """
    seen_lower: dict[str, str] = {}
    for raw in paths:
        vp = sanitize_virtual_path(raw)
        low = vp.lower()
        prev = seen_lower.get(low)
        if prev is not None:
            raise CaseCollisionError(
                f"case-insensitive virtual path collision: {vp!r} collides with {prev!r}"
            )
        seen_lower[low] = vp
    return seen_lower


def canonical_manifest_bytes(manifest: dict[str, Any]) -> bytes:
    """Match encoding/json.Marshal on protocol.Manifest as used for CAS upload."""
    # The CLI re-encodes structs in declared field order and omits empty optionals.
    payload = {key: manifest[key] for key in ("schema_version", "main_blend_path", "blender_version")}
    if manifest.get("ocio_config_path"):
        payload["ocio_config_path"] = manifest["ocio_config_path"]
    entries = []
    for item in manifest["entries"]:
        entry = {key: item[key] for key in ("virtual_path", "sha256", "size_bytes", "category")}
        if item.get("shared_hint"):
            entry["shared_hint"] = item["shared_hint"]
        entries.append(entry)
    payload["entries"] = entries
    if manifest.get("preflight_notes"):
        payload["preflight_notes"] = manifest["preflight_notes"]
    raw = json.dumps(payload, ensure_ascii=False, separators=(",", ":"), allow_nan=False)
    escapes = {ord(c): f"\\u{ord(c):04x}" for c in "<>&\u2028\u2029"}
    return raw.translate(escapes).encode("utf-8")


def validate_manifest(manifest: dict[str, Any], *, reject_reserved_tx_dir: bool = True) -> None:
    """Validate a manifest dict against Wave-0 Go protocol.ValidateManifest rules."""
    if not isinstance(manifest, dict):
        raise ManifestValidationError("manifest must be a dict")
    schema_version = manifest.get("schema_version")
    if schema_version != 1 or isinstance(schema_version, bool):
        raise ManifestValidationError(f"unsupported manifest schema_version {schema_version!r}")

    raw_main = manifest.get("main_blend_path", "")
    try:
        main_path = sanitize_virtual_path(raw_main)
    except InvalidVirtualPathError as exc:
        raise ManifestValidationError(f"main_blend_path: {exc}") from exc
    if not main_path.lower().endswith(".blend"):
        raise ManifestValidationError("main_blend_path must end in .blend")

    ocio_path = manifest.get("ocio_config_path")
    if ocio_path:
        try:
            ocio_clean = sanitize_virtual_path(ocio_path)
            if reject_reserved_tx_dir:
                validate_not_reserved_tx_cache(ocio_clean)
        except InvalidVirtualPathError as exc:
            raise ManifestValidationError(f"ocio_config_path: {exc}") from exc

    entries = manifest.get("entries")
    if not isinstance(entries, list) or len(entries) == 0:
        raise ManifestValidationError("manifest entries cannot be empty")
    if len(entries) > MAX_MANIFEST_ENTRIES:
        raise ManifestValidationError("manifest entry count exceeds limit")

    seen_lower: dict[str, str] = {}
    main_found = False
    ocio_found = not bool(ocio_path)
    for idx, entry in enumerate(entries):
        if not isinstance(entry, dict):
            raise ManifestValidationError(f"entries[{idx}] must be an object")
        try:
            vp = sanitize_virtual_path(entry.get("virtual_path", ""))
            if reject_reserved_tx_dir:
                validate_not_reserved_tx_cache(vp)
        except InvalidVirtualPathError as exc:
            raise ManifestValidationError(f"entries[{idx}].virtual_path: {exc}") from exc

        sha = entry.get("sha256", "")
        if not is_valid_sha256_hex(sha):
            raise ManifestValidationError(f"entries[{idx}].sha256 invalid")

        size_bytes = entry.get("size_bytes")
        if not isinstance(size_bytes, int) or isinstance(size_bytes, bool) or size_bytes < 0:
            raise ManifestValidationError(f"entries[{idx}].size_bytes negative or invalid")

        category = entry.get("category", "")
        if category not in VALID_MANIFEST_CATEGORIES:
            raise ManifestValidationError(f"entries[{idx}].category invalid: {category!r}")

        low = vp.lower()
        if low in seen_lower:
            raise CaseCollisionError(
                f"case-insensitive virtual path collision: {vp!r} collides with {seen_lower[low]!r}"
            )
        seen_lower[low] = vp
        if vp == main_path:
            main_found = True
        if ocio_path and vp == sanitize_virtual_path(ocio_path):
            ocio_found = True

    if not main_found:
        raise ManifestValidationError(
            f"main_blend_path {main_path!r} missing from manifest entries"
        )
    if ocio_path and not ocio_found:
        raise ManifestValidationError(
            f"ocio_config_path {ocio_path!r} missing from manifest entries"
        )


def _truncate_utf8(text: str, max_bytes: int) -> str:
    encoded = text.encode("utf-8")
    if len(encoded) <= max_bytes:
        return text
    truncated = encoded[:max_bytes]
    return truncated.decode("utf-8", errors="ignore")


def sanitize_segment(segment: str, fallback: str = "asset", max_bytes: int = 120) -> str:
    """Sanitize a single path segment to satisfy cross-OS SanitizeVirtualPath rules."""
    cleaned = _ILLEGAL_FILENAME_RE.sub("_", (segment or "").strip())
    cleaned = cleaned.rstrip(" .")
    if not cleaned or cleaned in (".", ".."):
        cleaned = fallback
    if is_windows_reserved_name(cleaned):
        cleaned = "_" + cleaned
    cleaned = _truncate_utf8(cleaned, max_bytes).rstrip(" .")
    if not cleaned or cleaned in (".", ".."):
        cleaned = fallback
    if is_windows_reserved_name(cleaned):
        cleaned = "_" + cleaned
    return cleaned


def sanitize_filename(
    filename: str,
    fallback: str = "asset",
    max_bytes: int = 120,
    *,
    preserve_udim_tag: bool = False,
) -> str:
    """Sanitize a filename while preserving its extension (and optional <UDIM> token)."""
    base_name = os.path.basename((filename or "").replace("\\", "/"))
    udim_placeholder = "__RAYFLOCK_UDIM_TOKEN__"
    if preserve_udim_tag and "<UDIM>" in base_name:
        base_name = base_name.replace("<UDIM>", udim_placeholder)

    stem, ext = posixpath.splitext(base_name)
    # Clean extension (keep leading dot + safe alnum/underscore/hyphen chars)
    clean_ext = ""
    if ext:
        ext_body = _ILLEGAL_FILENAME_RE.sub("", ext[1:]).rstrip(" .")
        if ext_body:
            clean_ext = "." + _truncate_utf8(ext_body, 24)

    max_stem_bytes = max(16, max_bytes - len(clean_ext.encode("utf-8")))
    clean_stem = sanitize_segment(stem, fallback=fallback, max_bytes=max_stem_bytes)
    result = clean_stem + clean_ext
    if is_windows_reserved_name(result):
        result = "_" + result
    if preserve_udim_tag:
        result = result.replace(udim_placeholder, "<UDIM>")
    return result


def sha256_bytes(data: bytes) -> str:
    """Return lowercase hex SHA-256 digest of bytes."""
    return hashlib.sha256(data).hexdigest()


def sha256_file_and_size(
    path: Path | str,
    chunk_size: int = DEFAULT_HASH_CHUNK_SIZE,
) -> tuple[str, int]:
    """Stream a file to compute its lowercase SHA-256 hex digest and exact byte size."""
    h = hashlib.sha256()
    total = 0
    with open(path, "rb") as stream:
        while True:
            chunk = stream.read(chunk_size)
            if not chunk:
                break
            h.update(chunk)
            total += len(chunk)
    return h.hexdigest(), total


def sha256_file(path: Path | str, chunk_size: int = DEFAULT_HASH_CHUNK_SIZE) -> str:
    """Stream a file and return its lowercase SHA-256 hex digest."""
    digest, _ = sha256_file_and_size(path, chunk_size=chunk_size)
    return digest


def build_cas_vpath(
    subdir: str,
    sha256_hex: str,
    filename: str,
    *,
    hash_prefix_len: int = 16,
) -> str:
    """Build a sanitized POSIX virtual path `cas/<subdir>/<hash_prefix>_<safe_name>`."""
    clean_sub = "/".join(sanitize_segment(p, fallback="misc") for p in subdir.strip("/").split("/") if p)
    safe_name = sanitize_filename(filename, fallback="asset")
    prefix = sha256_hex[:hash_prefix_len].lower()
    if clean_sub:
        raw = f"cas/{clean_sub}/{prefix}_{safe_name}"
    else:
        raw = f"cas/{prefix}_{safe_name}"
    vp = sanitize_virtual_path(raw)
    validate_not_reserved_tx_cache(vp)
    return vp


def blender_relative_path(
    target_vpath: str,
    from_blend_vpath: str = "main.blend",
    *,
    trailing_slash: bool = False,
) -> str:
    """Compute a cross-OS POSIX Blender relative path (`//...`) from one virtual path to another.

    Handles both normal virtual paths and UDIM templates containing `<UDIM>`.
    Always emits forward slashes `/` regardless of host OS.
    """
    from_clean = sanitize_virtual_path(from_blend_vpath)
    udim_sentinel = "__RAYFLOCK_UDIM__"
    has_udim = "<UDIM>" in target_vpath
    check_target = target_vpath.replace("<UDIM>", udim_sentinel) if has_udim else target_vpath
    target_clean = sanitize_virtual_path(check_target)
    if has_udim:
        target_clean = target_clean.replace(udim_sentinel, "<UDIM>")

    from_dir = posixpath.dirname(from_clean) or "."
    rel = posixpath.relpath(target_clean, start=from_dir)
    rel = rel.replace("\\", "/")
    if trailing_slash and not rel.endswith("/"):
        rel += "/"
    return "//" + rel


class CaseSafePathAllocator:
    """Tracks virtual paths in a trace session and prevents cross-OS case collisions."""

    def __init__(self) -> None:
        # lowercase vpath -> (exact vpath, sha256)
        self._entries: dict[str, tuple[str, str]] = {}

    def register_exact(self, virtual_path: str, sha256_hex: str) -> str:
        """Register an exact virtual path, deduplicating identical (vpath, sha256) pairs.

        Raises CaseCollisionError if a different case variant or different content
        tries to occupy the same case-insensitive path.
        """
        vp = sanitize_virtual_path(virtual_path)
        validate_not_reserved_tx_cache(vp)
        low = vp.lower()
        existing = self._entries.get(low)
        if existing is not None:
            prev_vp, prev_sha = existing
            if prev_vp == vp and prev_sha == sha256_hex:
                return vp
            raise CaseCollisionError(
                f"case-insensitive virtual path collision: {vp!r} collides with {prev_vp!r}"
            )
        self._entries[low] = (vp, sha256_hex)
        return vp

    def allocate_unique(self, preferred_vpath: str, sha256_hex: str) -> str:
        """Allocate preferred_vpath or disambiguate with a numeric suffix if case-colliding."""
        vp = sanitize_virtual_path(preferred_vpath)
        validate_not_reserved_tx_cache(vp)
        low = vp.lower()
        existing = self._entries.get(low)
        if existing is not None:
            prev_vp, prev_sha = existing
            if prev_vp == vp and prev_sha == sha256_hex:
                return vp
            parent = posixpath.dirname(vp)
            base = posixpath.basename(vp)
            stem, ext = posixpath.splitext(base)
            counter = 2
            while True:
                cand_base = f"{stem}_{counter}{ext}"
                cand = f"{parent}/{cand_base}" if parent else cand_base
                cand = sanitize_virtual_path(cand)
                cand_low = cand.lower()
                if cand_low not in self._entries:
                    self._entries[cand_low] = (cand, sha256_hex)
                    return cand
                if self._entries[cand_low] == (cand, sha256_hex):
                    return cand
                counter += 1
        self._entries[low] = (vp, sha256_hex)
        return vp
