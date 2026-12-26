# SPDX-License-Identifier: GPL-3.0-or-later
"""Custom $OCIO configuration closure parser & CAS path mapper.

Reads $OCIO (or an explicit config path), parses search_path and all LUT/ICC
file references (src:, .spi1d, .spi3d, .cube, .clf, .ctf, .lut, .icc, etc.),
resolves them relative to config.ocio, and maps the full closure under cas/ocio/...
preserving relative directory structure so Workers can run with:
    OCIO=<sandbox>/cas/ocio/config.ocio
"""

from __future__ import annotations

from dataclasses import dataclass, field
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
    sha256_bytes,
    sha256_file_and_size,
)

OCIO_LUT_EXTENSIONS = frozenset({
    ".spi1d",
    ".spi3d",
    ".spimtx",
    ".cube",
    ".clf",
    ".ctf",
    ".lut",
    ".3dl",
    ".csp",
    ".icc",
    ".icm",
    ".ccc",
    ".cc",
    ".cdl",
    ".vf",
    ".mga",
    ".m3d",
    ".cub",
    ".iridas_cube",
})

_SRC_FLOW_RE = re.compile(
    r"""(?<![A-Za-z0-9_-])src\s*:\s*(?:"([^"\r\n]+)"|'([^'\r\n]+)'|([^\s,\}\]\r\n#]+))"""
)
_LUT_EXT_PATTERN = "|".join(re.escape(ext.lstrip(".")) for ext in sorted(OCIO_LUT_EXTENSIONS))
_GENERIC_LUT_REF_RE = re.compile(
    rf"""(?:"([^"\r\n]+\.(?:{_LUT_EXT_PATTERN}))"|'([^'\r\n]+\.(?:{_LUT_EXT_PATTERN}))'|(?<![A-Za-z0-9_./-])([A-Za-z0-9_./\\$-]+\.(?:{_LUT_EXT_PATTERN}))(?![A-Za-z0-9_-]))""",
    re.IGNORECASE,
)
_ENV_VAR_RE = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)")


@dataclass
class OCIOAssetFile:
    virtual_path: str
    local_path: Path
    sha256: str
    size_bytes: int
    category: str = "ocio"
    is_config: bool = False


@dataclass
class OCIOTraceResult:
    config_source_path: Optional[Path] = None
    ocio_config_vpath: str = ""
    files: list[OCIOAssetFile] = field(default_factory=list)
    missing_files: list[str] = field(default_factory=list)
    notes: list[str] = field(default_factory=list)
    builtin_uri: Optional[str] = None


def _strip_yaml_comment(line: str) -> str:
    """Strip YAML # comments outside single or double quotes."""
    in_single = False
    in_double = False
    escaped = False
    for idx, ch in enumerate(line):
        if escaped:
            escaped = False
            continue
        if ch == "\\" and in_double:
            escaped = True
            continue
        if ch == "'" and not in_double:
            in_single = not in_single
        elif ch == '"' and not in_single:
            in_double = not in_double
        elif ch == "#" and not in_single and not in_double:
            if idx == 0 or line[idx - 1].isspace():
                return line[:idx]
    return line


def _unquote(val: str) -> str:
    val = val.strip()
    if len(val) >= 2 and ((val[0] == '"' and val[-1] == '"') or (val[0] == "'" and val[-1] == "'")):
        return val[1:-1]
    return val


def parse_ocio_config(text: str) -> tuple[list[str], dict[str, str], list[str]]:
    """Parse search_path entries, environment defaults, and referenced LUT/file paths.

    Returns (search_paths, environment_vars, referenced_srcs).
    """
    lines = text.splitlines()
    search_paths: list[str] = []
    env_vars: dict[str, str] = {}
    references: list[str] = []
    seen_refs: set[str] = set()

    def add_ref(raw_ref: str) -> None:
        cleaned = raw_ref.strip()
        if not cleaned or cleaned in seen_refs:
            return
        seen_refs.add(cleaned)
        references.append(cleaned)

    def add_search_entry(raw_val: str) -> None:
        val = _unquote(raw_val)
        if not val:
            return
        # OCIO search_path uses ':' on POSIX (and ';' or ':' across configs),
        # while avoiding splitting Windows drive letters like C:\luts.
        parts = re.split(r"[;:\n]+", val) if not re.match(r"^[A-Za-z]:[\\/]", val) else [val]
        for part in parts:
            p = part.strip()
            if p and p not in search_paths:
                search_paths.append(p)

    transform = None
    idx = 0
    total = len(lines)
    while idx < total:
        raw_line = _strip_yaml_comment(lines[idx])
        stripped = raw_line.strip()
        if not stripped:
            idx += 1
            continue

        # Top-level search_path:
        if re.match(r"^search_path\s*:", raw_line):
            after = raw_line.split(":", 1)[1].strip()
            if after:
                if after.startswith("[") and after.endswith("]"):
                    for item in after[1:-1].split(","):
                        add_search_entry(item)
                else:
                    add_search_entry(after)
                idx += 1
                continue
            # Multi-line YAML sequence under search_path:
            idx += 1
            while idx < total:
                sub_raw = _strip_yaml_comment(lines[idx])
                sub_stripped = sub_raw.strip()
                if not sub_stripped:
                    idx += 1
                    continue
                if sub_raw.startswith((" ", "\t")) and sub_stripped.startswith("-"):
                    item = sub_stripped[1:].strip()
                    add_search_entry(item)
                    idx += 1
                else:
                    break
            continue

        # Top-level environment:
        if re.match(r"^environment\s*:", raw_line):
            after = raw_line.split(":", 1)[1].strip()
            if after.startswith("{") and after.endswith("}"):
                for pair in after[1:-1].split(","):
                    if ":" in pair:
                        k, v = pair.split(":", 1)
                        env_vars[k.strip()] = _unquote(v)
                idx += 1
                continue
            idx += 1
            while idx < total:
                sub_raw = _strip_yaml_comment(lines[idx])
                sub_stripped = sub_raw.strip()
                if not sub_stripped:
                    idx += 1
                    continue
                if sub_raw.startswith((" ", "\t")) and ":" in sub_stripped:
                    k, v = sub_stripped.split(":", 1)
                    env_vars[k.strip()] = _unquote(v)
                    idx += 1
                else:
                    break
            continue

        # ColorSpaceTransform and DisplayViewTransform also use src, but name
        # a color space. Only FileTransform refers to a file (flow or block).
        tag = re.search(r"!<(\w+Transform)>", raw_line)
        if tag:
            transform = tag.group(1)
        if transform == "FileTransform":
            for m in _SRC_FLOW_RE.finditer(raw_line):
                add_ref(m.group(1) or m.group(2) or m.group(3))

        # Fallback: any explicit LUT/ICC file path reference on the line
        for m in _GENERIC_LUT_REF_RE.finditer(raw_line):
            ref = m.group(1) or m.group(2) or m.group(3)
            if ref:
                add_ref(ref)

        idx += 1

    return search_paths, env_vars, references


def _expand_ocio_vars(value: str, env_vars: dict[str, str]) -> str:
    def _replace(match: re.Match[str]) -> str:
        name = match.group(1) or match.group(2)
        if name in env_vars:
            return env_vars[name]
        return os.environ.get(name, match.group(0))

    return _ENV_VAR_RE.sub(_replace, value)


def _resolve_ocio_reference(
    raw_ref: str,
    config_dir: Path,
    search_paths: list[str],
    env_vars: dict[str, str],
) -> Optional[Path]:
    expanded = _expand_ocio_vars(raw_ref, env_vars).replace("\\", "/")
    candidate_direct = Path(expanded)
    if candidate_direct.is_absolute():
        return candidate_direct.resolve() if candidate_direct.is_file() else None

    for sp in search_paths:
        sp_expanded = _expand_ocio_vars(sp, env_vars).replace("\\", "/")
        sp_path = Path(sp_expanded)
        base = sp_path if sp_path.is_absolute() else (config_dir / sp_path)
        candidate = (base / expanded)
        if candidate.is_file():
            return candidate.resolve()

    fallback = config_dir / expanded
    if fallback.is_file():
        return fallback.resolve()
    return None


def _relative_posix_inside(target: Path, root: Path) -> Optional[str]:
    """Return a clean POSIX path relative to root, or None if target escapes root."""
    try:
        rel = target.resolve().relative_to(root.resolve())
    except ValueError:
        return None
    parts = [sanitize_segment(p, fallback="ocio") for p in rel.parts[:-1]]
    parts.append(sanitize_filename(rel.parts[-1], fallback="lut"))
    return posixpath.join(*parts)


def _ensure_ocio_search_path(text: str, extra_dir: str = "_external") -> str:
    """Ensure `extra_dir` is listed in `search_path:` so OCIO resolves relocated external LUTs."""
    lines = text.splitlines()
    out: list[str] = []
    idx = 0
    found = False
    total = len(lines)

    while idx < total:
        line = lines[idx]
        if not found and re.match(r"^search_path\s*:", line):
            found = True
            prefix, rest = line.split(":", 1)
            stripped = rest.strip()
            if stripped:
                if stripped.startswith("[") and stripped.endswith("]"):
                    inner = stripped[1:-1].strip()
                    new_inner = f"{inner}, {extra_dir}" if inner else extra_dir
                    out.append(f"{prefix}: [{new_inner}]")
                else:
                    unq = _unquote(stripped)
                    # Strip any absolute or parent-escaping search_path entries? Keep relative in-tree ones + extra_dir.
                    parts = [p.strip() for p in re.split(r"[;:]+", unq) if p.strip()]
                    if extra_dir not in parts:
                        parts.append(extra_dir)
                    out.append(f"{prefix}: {':'.join(parts)}")
                idx += 1
                continue
            # Multi-line YAML sequence under search_path:
            out.append(line)
            idx += 1
            indent = "  "
            already = False
            while idx < total:
                sub = lines[idx]
                sub_s = sub.strip()
                if not sub_s or sub_s.startswith("#"):
                    out.append(sub)
                    idx += 1
                    continue
                if sub.startswith((" ", "\t")) and sub_s.startswith("-"):
                    indent = sub[: len(sub) - len(sub.lstrip(" \t"))]
                    if _unquote(sub_s[1:].strip()) == extra_dir:
                        already = True
                    out.append(sub)
                    idx += 1
                else:
                    break
            if not already:
                out.append(f"{indent}- {extra_dir}")
            continue
        out.append(line)
        idx += 1

    if not found:
        # Insert after ocio_profile_version if present, else at top.
        insert_at = 0
        for i, l in enumerate(out):
            if l.strip().startswith("ocio_profile_version"):
                insert_at = i + 1
                break
        out.insert(insert_at, f"search_path: {extra_dir}")
    return "\n".join(out) + ("\n" if text.endswith("\n") else "")


def trace_ocio_config(
    staging_dir: Path | str,
    explicit_config_path: Optional[str | Path] = None,
    *,
    env_ocio: Optional[str] = None,
) -> OCIOTraceResult:
    """Resolve and stage a custom $OCIO config and all referenced LUT/ICC files.

    If neither explicit_config_path nor $OCIO is set, returns an empty OCIOTraceResult
    (Worker uses Blender's built-in OCIO config).
    """
    result = OCIOTraceResult()
    raw = str(explicit_config_path).strip() if explicit_config_path else ""
    if not raw:
        raw = (env_ocio if env_ocio is not None else os.environ.get("OCIO", "")).strip()
    if not raw:
        return result

    if raw.lower().startswith("ocio://"):
        result.builtin_uri = raw
        result.notes.append(f"Built-in OCIO URI active ({raw}); no external OCIO files staged")
        return result

    config_path = Path(raw).expanduser().resolve()
    result.config_source_path = config_path
    if not config_path.is_file():
        result.missing_files.append(str(config_path))
        result.notes.append(f"Configured OCIO config missing on disk: {config_path}")
        return result

    config_dir = config_path.parent
    raw_text = config_path.read_text(encoding="utf-8", errors="replace")
    search_paths, env_vars, references = parse_ocio_config(raw_text)

    config_filename = sanitize_filename(config_path.name, fallback="config.ocio")
    config_vpath = sanitize_virtual_path(f"cas/ocio/{config_filename}")
    result.ocio_config_vpath = config_vpath

    rewritten_text = raw_text
    external_rewrites: dict[str, str] = {}
    staged_by_vpath: dict[str, OCIOAssetFile] = {}

    for raw_ref in references:
        resolved = _resolve_ocio_reference(raw_ref, config_dir, search_paths, env_vars)
        if resolved is None:
            result.missing_files.append(f"OCIO:{raw_ref}")
            continue
        if resolved == config_path:
            continue

        sha, size = sha256_file_and_size(resolved)
        rel_inside = _relative_posix_inside(resolved, config_dir)
        if rel_inside is not None:
            vpath = sanitize_virtual_path(f"cas/ocio/{rel_inside}")
        else:
            # External LUT outside config_dir: pull inside cas/ocio/_external/
            # and rewrite src reference + search_path in the staged config copy so no '..' escapes!
            ext_name = f"{sha[:16]}_{sanitize_filename(resolved.name, fallback='lut')}"
            vpath = sanitize_virtual_path(f"cas/ocio/_external/{ext_name}")
            external_rewrites[raw_ref] = ext_name

        if vpath not in staged_by_vpath:
            staged_by_vpath[vpath] = OCIOAssetFile(
                virtual_path=vpath,
                local_path=resolved,
                sha256=sha,
                size_bytes=size,
                category="ocio",
                is_config=False,
            )

    if external_rewrites:
        for old_ref, new_name in external_rewrites.items():
            rewritten_text = rewritten_text.replace(old_ref, new_name)
        rewritten_text = _ensure_ocio_search_path(rewritten_text, "_external")
        staging_root = Path(staging_dir)
        staging_root.mkdir(parents=True, exist_ok=True)
        staged_cfg = staging_root / f"rewritten_{config_filename}"
        cfg_bytes = rewritten_text.encode("utf-8")
        staged_cfg.write_bytes(cfg_bytes)
        cfg_sha = sha256_bytes(cfg_bytes)
        cfg_size = len(cfg_bytes)
        config_local = staged_cfg
        result.notes.append(
            f"Rewrote {len(external_rewrites)} out-of-tree OCIO LUT reference(s) into cas/ocio/_external/"
        )
    else:
        cfg_sha, cfg_size = sha256_file_and_size(config_path)
        config_local = config_path

    config_entry = OCIOAssetFile(
        virtual_path=config_vpath,
        local_path=config_local,
        sha256=cfg_sha,
        size_bytes=cfg_size,
        category="ocio",
        is_config=True,
    )

    all_files = [config_entry] + [staged_by_vpath[k] for k in sorted(staged_by_vpath)]
    # Enforce zero case-insensitive collisions across the OCIO closure.
    check_case_collisions([f.virtual_path for f in all_files])

    result.files = all_files
    result.notes.append(
        f"Packaged custom OCIO config at {config_vpath} with {len(staged_by_vpath)} LUT/ICC file(s)"
    )
    return result
