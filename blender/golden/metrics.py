# SPDX-License-Identifier: GPL-3.0-or-later
"""OpenImageIO + NumPy perceptual & numerical verifier for RayFlock Golden Gates 4A–4D.

Runs inside Blender's bundled Python (OpenImageIO + NumPy) to compute:
- Windowed 8x8 SSIM (Wang et al., luminance + per-channel RGB)
- PSNR (dB)
- |Δμ| (absolute mean luminance & channel delta)
- Max absolute pixel difference
- Premultiplied Alpha verification composited over 3 backgrounds:
    * black:        (0.0, 0.0, 0.0)
    * white:        (1.0, 1.0, 1.0)
    * cyan_magenta: (0.15, 0.75, 0.85)
"""

from __future__ import annotations

import argparse
import json
import math
from pathlib import Path
import sys
from typing import Any

import numpy as np
import OpenImageIO as oiio

try:
    import bpy  # type: ignore[import-not-found]
except ImportError:
    bpy = None

METRICS_JSON_MARKER = "RAYFLOCK_METRICS_JSON:"

ALPHA_BACKGROUNDS: dict[str, tuple[float, float, float]] = {
    "black": (0.0, 0.0, 0.0),
    "white": (1.0, 1.0, 1.0),
    "cyan_magenta": (0.15, 0.75, 0.85),
}

# Monotonic ceiling for identical / sub-1e-18 MSE images (strict JSON safe; no Infinity).
PSNR_EXACT_CEILING_DB = 180.0


def tonemap_srgb(linear_rgb: np.ndarray) -> np.ndarray:
    """Reinhard + sRGB display-referred transfer for linear HDR EXR perceptual scoring."""
    clamped = np.maximum(linear_rgb.astype(np.float64), 0.0)
    mapped = clamped / (1.0 + clamped)
    srgb = np.where(
        mapped <= 0.0031308,
        mapped * 12.92,
        1.055 * np.power(mapped, 1.0 / 2.4) - 0.055,
    )
    return np.clip(srgb, 0.0, 1.0)


def to_rec709_luma(rgb: np.ndarray) -> np.ndarray:
    """Convert RGB float array [..., 3+] to Rec.709 luminance."""
    arr = rgb.astype(np.float64)
    if arr.ndim == 2:
        return arr
    return 0.2126 * arr[:, :, 0] + 0.7152 * arr[:, :, 1] + 0.0722 * arr[:, :, 2]


def _ssim_2d_windowed(a: np.ndarray, b: np.ndarray, win: int = 8, data_range: float = 1.0) -> float:
    """Exact 8x8 sliding-window SSIM (Wang et al. 2004) in float64 with bounded strip memory."""
    a64 = np.ascontiguousarray(a, dtype=np.float64)
    b64 = np.ascontiguousarray(b, dtype=np.float64)
    if a64.shape != b64.shape:
        raise ValueError(f"SSIM shape mismatch: {a64.shape} vs {b64.shape}")

    c1 = (0.01 * data_range) ** 2
    c2 = (0.03 * data_range) ** 2
    h, w = a64.shape
    if h < win or w < win:
        mu_a = float(a64.mean())
        mu_b = float(b64.mean())
        da = a64 - mu_a
        db = b64 - mu_b
        var_a = float(np.mean(da * da))
        var_b = float(np.mean(db * db))
        cov_ab = float(np.mean(da * db))
        num = (2.0 * mu_a * mu_b + c1) * (2.0 * cov_ab + c2)
        den = (mu_a * mu_a + mu_b * mu_b + c1) * (var_a + var_b + c2)
        return float(num / den)

    # Process in horizontal strips of output windows to cap temporary memory on large frames.
    out_rows = h - win + 1
    out_cols = w - win + 1
    strip_out = 128
    ssim_sum = 0.0
    total_windows = out_rows * out_cols

    for r0 in range(0, out_rows, strip_out):
        r1 = min(r0 + strip_out, out_rows)
        sa = a64[r0 : r1 + win - 1, :]
        sb = b64[r0 : r1 + win - 1, :]
        wa = np.lib.stride_tricks.sliding_window_view(sa, (win, win))
        wb = np.lib.stride_tricks.sliding_window_view(sb, (win, win))
        mu_a = wa.mean(axis=(-2, -1))
        mu_b = wb.mean(axis=(-2, -1))
        da = wa - mu_a[..., None, None]
        db = wb - mu_b[..., None, None]
        var_a = np.mean(da * da, axis=(-2, -1))
        var_b = np.mean(db * db, axis=(-2, -1))
        cov_ab = np.mean(da * db, axis=(-2, -1))
        num = (2.0 * mu_a * mu_b + c1) * (2.0 * cov_ab + c2)
        den = (mu_a * mu_a + mu_b * mu_b + c1) * (var_a + var_b + c2)
        ssim_sum += float(np.sum(num / den))

    return ssim_sum / float(total_windows)


def compute_ssim(img_a: np.ndarray, img_b: np.ndarray, win: int = 8) -> dict[str, float]:
    """Compute windowed 8x8 SSIM on Rec.709 luminance and across RGB channels."""
    a = img_a.astype(np.float64)
    b = img_b.astype(np.float64)
    if a.shape != b.shape:
        raise ValueError(f"image shape mismatch: {a.shape} vs {b.shape}")
    if a.ndim == 2:
        val = _ssim_2d_windowed(a, b, win=win)
        return {"ssim": val, "ssim_luma": val, "ssim_rgb": val}
    if a.shape[2] < 3:
        vals = [_ssim_2d_windowed(a[:, :, c], b[:, :, c], win=win) for c in range(a.shape[2])]
        mean_v = float(np.mean(vals))
        return {"ssim": mean_v, "ssim_luma": mean_v, "ssim_rgb": mean_v}

    luma_ssim = _ssim_2d_windowed(to_rec709_luma(a[:, :, :3]), to_rec709_luma(b[:, :, :3]), win=win)
    ch_ssims = [
        _ssim_2d_windowed(a[:, :, c], b[:, :, c], win=win)
        for c in range(3)
    ]
    rgb_ssim = float(np.mean(ch_ssims))
    return {
        "ssim": float(min(luma_ssim, rgb_ssim)),
        "ssim_luma": float(luma_ssim),
        "ssim_rgb": float(rgb_ssim),
    }


def compute_psnr(img_a: np.ndarray, img_b: np.ndarray, data_range: float = 1.0) -> float:
    """Compute PSNR in dB over float64 arrays."""
    diff = img_a.astype(np.float64) - img_b.astype(np.float64)
    mse = float(np.mean(diff * diff))
    if mse <= (data_range * data_range) * 1e-18:
        return PSNR_EXACT_CEILING_DB
    return float(10.0 * math.log10((data_range * data_range) / mse))


def compute_pair_metrics(img_a: np.ndarray, img_b: np.ndarray) -> dict[str, Any]:
    """Compute SSIM, PSNR, |Δμ|, and max_abs_diff for two [0, 1] RGB(A) arrays."""
    a = img_a.astype(np.float64)[:, :, :3] if img_a.ndim == 3 else img_a.astype(np.float64)
    b = img_b.astype(np.float64)[:, :, :3] if img_b.ndim == 3 else img_b.astype(np.float64)
    if a.shape != b.shape:
        raise ValueError(f"shape mismatch: {a.shape} vs {b.shape}")

    ssim_info = compute_ssim(a, b, win=8)
    psnr_db = compute_psnr(a, b, data_range=1.0)
    luma_a = to_rec709_luma(a)
    luma_b = to_rec709_luma(b)
    mean_luma_delta = float(abs(luma_a.mean() - luma_b.mean()))
    mean_rgb_delta = float(abs(a.mean() - b.mean()))
    if a.ndim == 3:
        mean_channel_max_delta = float(np.max(np.abs(a.mean(axis=(0, 1)) - b.mean(axis=(0, 1)))))
    else:
        mean_channel_max_delta = mean_luma_delta
    mean_delta = float(max(mean_luma_delta, mean_channel_max_delta))
    max_abs_diff = float(np.max(np.abs(a - b)))
    mse = float(np.mean((a - b) ** 2))

    return {
        "ssim": round(ssim_info["ssim"], 8),
        "ssim_luma": round(ssim_info["ssim_luma"], 8),
        "ssim_rgb": round(ssim_info["ssim_rgb"], 8),
        "psnr_db": round(psnr_db, 4),
        "mean_delta": round(mean_delta, 8),
        "mean_luma_delta": round(mean_luma_delta, 8),
        "mean_rgb_delta": round(mean_rgb_delta, 8),
        "mean_channel_max_delta": round(mean_channel_max_delta, 8),
        "max_abs_diff": round(max_abs_diff, 8),
        "mse": mse,
        "exact_match": bool(mse == 0.0),
    }


def read_all_exr_subimages(path: str | Path) -> list[dict[str, Any]]:
    """Read every subimage of a single-part or multi-part OpenEXR using OpenImageIO."""
    inp = oiio.ImageInput.open(str(path))
    if inp is None:
        raise OSError(f"OIIO failed to open {path}: {oiio.geterror()}")
    parts: list[dict[str, Any]] = []
    try:
        idx = 0
        while inp.seek_subimage(idx, 0):
            spec = oiio.ImageSpec(inp.spec())
            pixels = inp.read_image(idx, 0, 0, spec.nchannels, oiio.FLOAT)
            if pixels is None:
                raise OSError(f"OIIO read_image failed on {path} subimage {idx}: {inp.geterror()}")
            name = spec.get_string_attribute("name") or spec.get_string_attribute("oiio:subimagename") or ""
            parts.append({
                "index": idx,
                "name": name,
                "width": spec.width,
                "height": spec.height,
                "nchannels": spec.nchannels,
                "channelnames": list(spec.channelnames),
                "compression": spec.get_string_attribute("compression") or "",
                "pixels": np.asarray(pixels, dtype=np.float64),
            })
            idx += 1
    finally:
        inp.close()
    if not parts:
        raise ValueError(f"EXR has zero subimages: {path}")
    return parts


def extract_combined_rgba_from_parts(parts: list[dict[str, Any]]) -> np.ndarray:
    """Locate and extract the linear premultiplied Combined RGBA pass across all subimages."""
    for part in parts:
        names = part["channelnames"]
        pname = part["name"]
        by_layer: dict[str, dict[str, int]] = {}
        for ci, ch in enumerate(names):
            stem, _, comp = ch.rpartition(".")
            if comp not in ("R", "G", "B", "A"):
                continue
            if not stem:
                stem = pname or "Combined"
            layer, _, pass_name = stem.rpartition(".")
            if pass_name == "Combined" or pname.endswith(".Combined"):
                by_layer.setdefault(layer, {})[comp] = ci
        for ch_map in by_layer.values():
            if all(c in ch_map for c in ("R", "G", "B", "A")):
                idxs = [ch_map[c] for c in ("R", "G", "B", "A")]
                return part["pixels"][:, :, idxs]
    raise ValueError(
        "No Combined RGBA pass found in EXR subimages: "
        + str([(p["name"], p["channelnames"]) for p in parts])
    )


def read_image_float(path: str | Path) -> tuple[np.ndarray, dict[str, Any]]:
    """Read a display-referred image (PNG/WebP/EXR) via OIIO as float64 [0, 1]."""
    p = Path(path)
    if not p.is_file():
        raise FileNotFoundError(f"image not found: {p}")
    inp = oiio.ImageInput.open(str(p))
    if inp is None:
        raise OSError(f"OIIO failed to open {p}: {oiio.geterror()}")
    try:
        spec = oiio.ImageSpec(inp.spec())
        pixels = inp.read_image(oiio.FLOAT)
        if pixels is None:
            raise OSError(f"OIIO read_image failed on {p}: {inp.geterror()}")
        arr = np.asarray(pixels, dtype=np.float64)
        meta = {
            "path": str(p),
            "file_size_bytes": p.stat().st_size,
            "width": int(spec.width),
            "height": int(spec.height),
            "channels": int(spec.nchannels),
            "channelnames": list(spec.channelnames),
            "format_name": inp.format_name(),
        }
    finally:
        inp.close()
    return arr, meta


def compare_exr_files(ref_path: str | Path, test_path: str | Path) -> dict[str, Any]:
    """Full Gate 4A multi-part EXR + 3-background premultiplied Alpha comparison."""
    ref_parts = read_all_exr_subimages(ref_path)
    test_parts = read_all_exr_subimages(test_path)

    ref_subimages = [p["name"] for p in ref_parts]
    test_subimages = [p["name"] for p in test_parts]
    subimage_layout_match = (
        len(ref_parts) == len(test_parts)
        and all(
            a["name"] == b["name"]
            and a["channelnames"] == b["channelnames"]
            and a["width"] == b["width"]
            and a["height"] == b["height"]
            for a, b in zip(ref_parts, test_parts)
        )
    )

    ref_rgba = extract_combined_rgba_from_parts(ref_parts)
    test_rgba = extract_combined_rgba_from_parts(test_parts)
    if ref_rgba.shape != test_rgba.shape:
        raise ValueError(f"Combined RGBA shape mismatch: {ref_rgba.shape} vs {test_rgba.shape}")

    if not (np.all(np.isfinite(ref_rgba)) and np.all(np.isfinite(test_rgba))):
        raise ValueError("Non-finite NaN/Inf values detected in Combined RGBA EXR")

    ref_srgb = tonemap_srgb(ref_rgba[:, :, :3])
    test_srgb = tonemap_srgb(test_rgba[:, :, :3])
    rgb_display = compute_pair_metrics(ref_srgb, test_srgb)

    linear_rgb_max_abs_diff = float(np.max(np.abs(ref_rgba[:, :, :3] - test_rgba[:, :, :3])))
    alpha_ref = ref_rgba[:, :, 3]
    alpha_test = test_rgba[:, :, 3]
    alpha_max_diff = float(np.max(np.abs(alpha_ref - alpha_test)))
    alpha_mean_diff = float(np.mean(np.abs(alpha_ref - alpha_test)))

    alpha_composites: dict[str, dict[str, Any]] = {}
    for bg_name, bg_rgb in ALPHA_BACKGROUNDS.items():
        bg_vec = np.array(bg_rgb, dtype=np.float64)[None, None, :]
        # Exact Porter-Duff premultiplied Over: C_over = C_premul + (1 - A) * B
        ref_over = tonemap_srgb(ref_rgba[:, :, :3] + (1.0 - ref_rgba[:, :, 3:4]) * bg_vec)
        test_over = tonemap_srgb(test_rgba[:, :, :3] + (1.0 - test_rgba[:, :, 3:4]) * bg_vec)
        alpha_composites[bg_name] = {
            "background_rgb": list(bg_rgb),
            **compute_pair_metrics(ref_over, test_over),
        }

    # Verify every subimage has finite pixels and summarize pass deltas.
    pass_summaries: dict[str, dict[str, Any]] = {}
    for rp, tp in zip(ref_parts, test_parts):
        pname = rp["name"] or f"subimage_{rp['index']}"
        if rp["pixels"].shape == tp["pixels"].shape:
            finite = bool(np.all(np.isfinite(rp["pixels"])) and np.all(np.isfinite(tp["pixels"])))
            diff = np.abs(rp["pixels"] - tp["pixels"])
            pass_summaries[pname] = {
                "channels": rp["channelnames"],
                "finite": finite,
                "max_abs_diff": round(float(np.max(diff)), 8),
                "mean_abs_diff": round(float(np.mean(diff)), 8),
            }

    total_px = int(alpha_ref.size)
    return {
        "ok": True,
        "mode": "compare-exr",
        "oiio_version": getattr(oiio, "VERSION_STRING", str(getattr(oiio, "__version__", ""))),
        "blender_version": list(bpy.app.version) if bpy is not None else None,
        "ref_path": str(ref_path),
        "test_path": str(test_path),
        "width": int(ref_rgba.shape[1]),
        "height": int(ref_rgba.shape[0]),
        "subimages_ref": ref_subimages,
        "subimages_test": test_subimages,
        "subimage_layout_match": subimage_layout_match,
        "rgb_display": rgb_display,
        "linear_rgb_max_abs_diff": round(linear_rgb_max_abs_diff, 8),
        "linear_hdr_peak": round(float(np.max(ref_rgba[:, :, :3])), 4),
        "alpha_max_diff": round(alpha_max_diff, 8),
        "alpha_mean_diff": round(alpha_mean_diff, 8),
        "alpha_stats": {
            "min": round(float(np.min(alpha_ref)), 6),
            "max": round(float(np.max(alpha_ref)), 6),
            "transparent_pixels": int(np.sum(alpha_ref < 0.01)),
            "partial_alpha_pixels": int(np.sum((alpha_ref >= 0.01) & (alpha_ref <= 0.99))),
            "opaque_pixels": int(np.sum(alpha_ref > 0.99)),
            "total_pixels": total_px,
        },
        "alpha_composites": alpha_composites,
        "passes": pass_summaries,
    }


def compare_image_files(ref_path: str | Path, test_path: str | Path) -> dict[str, Any]:
    """Compare two display-referred images (PNG/WebP/etc.) for Gates 4B and 4D."""
    ref_arr, ref_meta = read_image_float(ref_path)
    test_arr, test_meta = read_image_float(test_path)
    if ref_arr.shape[:2] != test_arr.shape[:2]:
        raise ValueError(f"image dimension mismatch: {ref_arr.shape} vs {test_arr.shape}")
    if ref_arr.ndim != 3 or ref_arr.shape[2] < 3 or test_arr.shape[2] < 3:
        raise ValueError(f"expected >=3 channels, got {ref_arr.shape} and {test_arr.shape}")
    if not (np.all(np.isfinite(ref_arr)) and np.all(np.isfinite(test_arr))):
        raise ValueError("Non-finite pixel values in compared images")

    metrics = compute_pair_metrics(ref_arr[:, :, :3], test_arr[:, :, :3])
    alpha_max_diff = None
    if ref_arr.shape[2] >= 4 and test_arr.shape[2] >= 4:
        alpha_max_diff = round(float(np.max(np.abs(ref_arr[:, :, 3] - test_arr[:, :, 3]))), 8)

    ref_luma = to_rec709_luma(ref_arr[:, :, :3])
    test_luma = to_rec709_luma(test_arr[:, :, :3])
    return {
        "ok": True,
        "mode": "compare-image",
        "oiio_version": getattr(oiio, "VERSION_STRING", str(getattr(oiio, "__version__", ""))),
        "blender_version": list(bpy.app.version) if bpy is not None else None,
        "ref": ref_meta,
        "test": test_meta,
        "metrics": metrics,
        "alpha_max_diff": alpha_max_diff,
        "ref_stats": {
            "luma_min": round(float(ref_luma.min()), 6),
            "luma_max": round(float(ref_luma.max()), 6),
            "luma_mean": round(float(ref_luma.mean()), 6),
            "luma_std": round(float(ref_luma.std()), 6),
            "rgb_dynamic_range": round(float(np.ptp(ref_arr[:, :, :3])), 6),
        },
        "test_stats": {
            "luma_min": round(float(test_luma.min()), 6),
            "luma_max": round(float(test_luma.max()), 6),
            "luma_mean": round(float(test_luma.mean()), 6),
            "luma_std": round(float(test_luma.std()), 6),
            "rgb_dynamic_range": round(float(np.ptp(test_arr[:, :, :3])), 6),
        },
    }


def inspect_single_image(
    path: str | Path,
    min_width: int = 1,
    min_height: int = 1,
) -> dict[str, Any]:
    """Validate an image file is non-empty, valid, finite, and visually non-degenerate."""
    arr, meta = read_image_float(path)
    finite = bool(np.all(np.isfinite(arr)))
    rgb = arr[:, :, :3] if arr.ndim == 3 and arr.shape[2] >= 3 else arr
    luma = to_rec709_luma(rgb)
    luma_min = float(luma.min())
    luma_max = float(luma.max())
    luma_mean = float(luma.mean())
    luma_std = float(luma.std())
    dyn_range = float(np.ptp(rgb))
    nonzero_pixels = int(np.count_nonzero(luma > 1e-4))
    valid = (
        meta["file_size_bytes"] > 0
        and meta["width"] >= min_width
        and meta["height"] >= min_height
        and finite
        and nonzero_pixels > 0
        and dyn_range > 0.15
        and luma_std > 0.02
    )
    return {
        "ok": True,
        "mode": "inspect-image",
        "valid": valid,
        "oiio_version": getattr(oiio, "VERSION_STRING", str(getattr(oiio, "__version__", ""))),
        "blender_version": list(bpy.app.version) if bpy is not None else None,
        "image": meta,
        "stats": {
            "finite": finite,
            "luma_min": round(luma_min, 6),
            "luma_max": round(luma_max, 6),
            "luma_mean": round(luma_mean, 6),
            "luma_std": round(luma_std, 6),
            "rgb_dynamic_range": round(dyn_range, 6),
            "nonzero_pixels": nonzero_pixels,
            "total_pixels": int(luma.size),
        },
    }


def _parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="RayFlock Golden OIIO + NumPy Metrics")
    sub = parser.add_subparsers(dest="command", required=True)

    p_exr = sub.add_parser("compare-exr", help="Compare two multi-part EXR files + 3-bg Alpha")
    p_exr.add_argument("--ref", required=True)
    p_exr.add_argument("--test", required=True)

    p_img = sub.add_parser("compare-image", help="Compare two display-referred images")
    p_img.add_argument("--ref", required=True)
    p_img.add_argument("--test", required=True)

    p_ins = sub.add_parser("inspect-image", help="Validate rendered image statistics")
    p_ins.add_argument("--path", required=True)
    p_ins.add_argument("--min-width", type=int, default=1)
    p_ins.add_argument("--min-height", type=int, default=1)

    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    if argv is None:
        raw = sys.argv
        argv = raw[raw.index("--") + 1 :] if "--" in raw else []
    args = _parse_args(argv)
    try:
        if args.command == "compare-exr":
            result = compare_exr_files(args.ref, args.test)
        elif args.command == "compare-image":
            result = compare_image_files(args.ref, args.test)
        elif args.command == "inspect-image":
            result = inspect_single_image(args.path, args.min_width, args.min_height)
        else:
            raise ValueError(f"unsupported command: {args.command}")
    except Exception as exc:
        import traceback

        traceback.print_exc()
        print(METRICS_JSON_MARKER + json.dumps({"ok": False, "error": str(exc)}), flush=True)
        return 1

    print(METRICS_JSON_MARKER + json.dumps(result), flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
