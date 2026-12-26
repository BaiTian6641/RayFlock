# SPDX-License-Identifier: Apache-2.0
"""RayFlock Wave-3 Stream M — Real Blender 5.3.1 Golden Regression Runner (Gates 4A–4D).

Pure Python stdlib orchestrator (zero Blender Python API imports) that drives
RayFlock's real production Blender scripts:
  - blender/runtime/probe_node.py
  - blender/runtime/render_slice.py
  - blender/runtime/render_frame.py
  - blender/finalizer/merge_exr_oiio.py
  - blender/finalizer/replay_finalize.py
  - blender/asset_tracer/tracer.py
  - blender/golden/scenes.py
  - blender/golden/metrics.py

Enforces all L4 quantitative gates:
  - Gate 4A (Alpha + Sample-Range 32+96 vs 128 spp):
      SSIM >= 0.9999, PSNR >= 60 dB, alpha_max_diff < 1e-4,
      all 3 premultiplied Alpha composites (black, white, cyan_magenta)
      SSIM >= 0.9999 & PSNR >= 60 dB.
  - Gate 4B (4-slice 16+32+48+32 -> OIIO merge -> ReplayEngine AgX + Glare +
      scene.compositor_effects + File Output vs direct render):
      SSIM >= 0.985, PSNR >= 34 dB, |Δμ| < 0.005,
      and redirected File Output artifact exists & matches direct File Output.
  - Gate 4C (EEVEE Metal Hardware Guard):
      Hardware EEVEE render exits 0 (not exit 78 software rasterizer),
      non-empty valid hardware renderer string, output PNG non-zero and valid.
  - Gate 4D (Asset Closure Render Regression):
      3-level linked .blend + Library Override + UDIM 1001/1002 + dirty unsaved
      texture + custom $OCIO config -> trace -> DELETE source tree -> materialize
      sandbox -> render -> SSIM >= 0.9999 & PSNR >= 60 dB vs pre-relocation render.
"""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
from typing import Any

REPO_ROOT = Path(__file__).resolve().parents[2]
BLENDER_DIR = REPO_ROOT / "blender"

# Frozen L4 Gate Thresholds (Wave-0 Section 6 + Stream M spec)
GATE4A_MIN_SSIM = 0.9999
GATE4A_MIN_PSNR_DB = 60.0
GATE4A_MAX_ALPHA_DIFF = 1e-4

GATE4B_MIN_SSIM = 0.985
GATE4B_MIN_PSNR_DB = 34.0
GATE4B_MAX_MEAN_DELTA = 0.005

GATE4D_MIN_SSIM = 0.9999
GATE4D_MIN_PSNR_DB = 60.0

EXPECTED_GATE4A_PASSES = (
    "ViewLayer.Combined",
    "ViewLayer.Depth",
    "ViewLayer.Normal",
    "ViewLayer.Denoising Albedo",
    "ViewLayer.Denoising Normal",
    "ViewLayer.Denoising Roughness",
    "ViewLayer.Denoising Depth",
)

GOLDEN_REPORT_MARKER = "RAYFLOCK_GOLDEN_REPORT_JSON:"


def default_blender_path() -> str:
    env_bin = os.environ.get("BLENDER_EXE")
    if env_bin:
        return env_bin
    mac_default = "/Applications/Blender.app/Contents/MacOS/Blender"
    if Path(mac_default).is_file():
        return mac_default
    found = shutil.which("blender")
    return found or mac_default


def scrubbed_env(extra: dict[str, str] | None = None, *, remove_ocio: bool = True) -> dict[str, str]:
    """Scrub PYTHON* vars (and optionally OCIO) matching RayFlock Worker security policy."""
    env = {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")}
    if remove_ocio:
        env.pop("OCIO", None)
    if sys.platform.startswith("linux"):
        env.pop("DISPLAY", None)
        env.pop("WAYLAND_DISPLAY", None)
        env["VK_LOADER_DRIVERS_DISABLE"] = "*lavapipe*,*lvp*,*swrast*"
    if extra:
        env.update(extra)
    return env


def run_blender_script(
    blender_bin: str,
    script_rel: str,
    script_args: list[str],
    *,
    marker: str,
    extra_env: dict[str, str] | None = None,
    timeout_s: int = 300,
) -> tuple[int, dict[str, Any], str]:
    """Run a script under headless Blender with --factory-startup --disable-autoexec."""
    script_path = (BLENDER_DIR / script_rel).resolve()
    if not script_path.is_file():
        raise FileNotFoundError(f"Blender script missing: {script_path}")

    cmd = [
        blender_bin,
        "--background",
        "--factory-startup",
        "--disable-autoexec",
        "--python-exit-code",
        "1",
        "--python",
        str(script_path),
        "--",
        *map(str, script_args),
    ]
    proc = subprocess.run(
        cmd,
        env=scrubbed_env(extra_env, remove_ocio=extra_env is None or "OCIO" not in extra_env),
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        timeout=timeout_s,
    )
    payload: dict[str, Any] = {}
    for line in proc.stdout.splitlines():
        if line.startswith(marker):
            payload = json.loads(line[len(marker) :])
    return proc.returncode, payload, proc.stdout


def must_run_blender(
    blender_bin: str,
    script_rel: str,
    script_args: list[str],
    *,
    marker: str,
    extra_env: dict[str, str] | None = None,
    timeout_s: int = 300,
    label: str = "",
) -> dict[str, Any]:
    rc, payload, out = run_blender_script(
        blender_bin,
        script_rel,
        script_args,
        marker=marker,
        extra_env=extra_env,
        timeout_s=timeout_s,
    )
    if rc != 0 or not payload or not payload.get("ok", False):
        tail = "\n".join(out.splitlines()[-40:])
        raise RuntimeError(
            f"{label or script_rel} failed (exit={rc}, ok={payload.get('ok')}):\n{tail}"
        )
    return payload


def write_spec(path: Path, data: dict[str, Any]) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(data, indent=2, default=str), encoding="utf-8")
    return path


# ---------------------------------------------------------------------------
# Gate 4A: Transparent-film Cycles 32+96 vs 128 spp + 3-bg Premultiplied Alpha
# ---------------------------------------------------------------------------

def run_gate_4a(blender_bin: str, device: str, work_dir: Path) -> dict[str, Any]:
    t0 = time.perf_counter()
    gate_dir = work_dir / "gate4a_alpha"
    gate_dir.mkdir(parents=True, exist_ok=True)

    scene_info = must_run_blender(
        blender_bin,
        "golden/scenes.py",
        ["build-gate4a", "--out-dir", str(gate_dir)],
        marker="RAYFLOCK_SCENE_JSON:",
        label="Gate 4A scene builder",
    )
    blend_path = scene_info["blend_path"]
    seed = scene_info["seed"]
    total_samples = scene_info["total_samples"]

    # 1. Direct 128 spp MultiLayer EXR via real render_frame.py
    direct_exr = gate_dir / "direct_128.exr"
    direct_spec = write_spec(
        gate_dir / "spec_direct.json",
        {
            "blend_path": blend_path,
            "output_dir": str(gate_dir),
            "output_path": str(direct_exr),
            "engine": "CYCLES",
            "frame_num": 1,
            "seed": seed,
            "total_samples": total_samples,
            "denoise": False,
            "denoise_policy": "RAW_ONLY",
            "raw": True,
            "output_format": "OPEN_EXR_MULTILAYER",
            "color_depth": 32,
            "exr_codec": "ZIP",
        },
    )
    direct_res = must_run_blender(
        blender_bin,
        "runtime/render_frame.py",
        [str(direct_spec), "--device", device],
        marker="RAYFLOCK_RESULT_JSON:",
        label="Gate 4A direct 128spp render_frame.py",
    )

    # 2. Two asymmetric slices (32 + 96 = 128 spp) via real render_slice.py
    slices: list[dict[str, Any]] = []
    slice_results: list[dict[str, Any]] = []
    for start, count in ((0, 32), (32, 96)):
        slice_path = gate_dir / f"slice_{start}_{count}.exr"
        slice_spec = write_spec(
            gate_dir / f"spec_slice_{start}_{count}.json",
            {
                "blend_path": blend_path,
                "output_dir": str(gate_dir),
                "output_path": str(slice_path),
                "engine": "CYCLES",
                "frame_num": 1,
                "seed": seed,
                "total_samples": total_samples,
                "sample_start": start,
                "sample_count": count,
            },
        )
        res = must_run_blender(
            blender_bin,
            "runtime/render_slice.py",
            [str(slice_spec), "--device", device],
            marker="RAYFLOCK_RESULT_JSON:",
            label=f"Gate 4A slice {start}+{count} render_slice.py",
        )
        slice_results.append(res)
        slices.append({"exr_path": res["output_path"], "sample_start": start, "sample_count": count})

    # 3. Merge slices via real merge_exr_oiio.py
    merged_exr = gate_dir / "merged_128.exr"
    merge_spec = write_spec(
        gate_dir / "spec_merge.json",
        {
            "merged_exr_path": str(merged_exr),
            "output_dir": str(gate_dir),
            "total_samples": total_samples,
            "slices": slices,
        },
    )
    merge_res = must_run_blender(
        blender_bin,
        "finalizer/merge_exr_oiio.py",
        [str(merge_spec), "--device", device],
        marker="RAYFLOCK_MERGE_JSON:",
        label="Gate 4A merge_exr_oiio.py",
    )

    # 4. Evaluate quantitative metrics + 3-background premultiplied Alpha composites
    metrics = must_run_blender(
        blender_bin,
        "golden/metrics.py",
        ["compare-exr", "--ref", str(direct_exr), "--test", str(merged_exr)],
        marker="RAYFLOCK_METRICS_JSON:",
        label="Gate 4A metrics compare-exr",
    )

    rgb = metrics["rgb_display"]
    alpha_max_diff = metrics["alpha_max_diff"]
    composites = metrics["alpha_composites"]
    subimages = metrics["subimages_test"]

    checks: dict[str, bool] = {
        "subimage_layout_match": bool(metrics["subimage_layout_match"]),
        "required_passes_present": all(p in subimages for p in EXPECTED_GATE4A_PASSES),
        "has_transparent_and_partial_alpha": (
            metrics["alpha_stats"]["transparent_pixels"] > 0
            and metrics["alpha_stats"]["partial_alpha_pixels"] > 0
            and metrics["alpha_stats"]["opaque_pixels"] > 0
        ),
        "rgb_ssim_ge_0_9999": rgb["ssim"] >= GATE4A_MIN_SSIM,
        "rgb_psnr_ge_60db": rgb["psnr_db"] >= GATE4A_MIN_PSNR_DB,
        "alpha_max_diff_lt_1e-4": alpha_max_diff < GATE4A_MAX_ALPHA_DIFF,
    }
    for bg_name in ("black", "white", "cyan_magenta"):
        bm = composites[bg_name]
        checks[f"alpha_{bg_name}_ssim_ge_0_9999"] = bm["ssim"] >= GATE4A_MIN_SSIM
        checks[f"alpha_{bg_name}_psnr_ge_60db"] = bm["psnr_db"] >= GATE4A_MIN_PSNR_DB

    passed = all(checks.values())
    return {
        "gate": "4A",
        "name": "Alpha + Sample-Range 32+96 vs 128 spp",
        "passed": passed,
        "checks": checks,
        "device_backend": direct_res["device_backend"],
        "sampling_pattern": slice_results[0]["sampling_pattern"],
        "subimages": subimages,
        "rgb_display": rgb,
        "linear_rgb_max_abs_diff": metrics["linear_rgb_max_abs_diff"],
        "alpha_max_diff": alpha_max_diff,
        "alpha_stats": metrics["alpha_stats"],
        "alpha_composites": composites,
        "timings_ms": {
            "direct_128": direct_res["duration_ms"],
            "slice_0_32": slice_results[0]["duration_ms"],
            "slice_32_96": slice_results[1]["duration_ms"],
            "oiio_merge": merge_res["duration_ms"],
            "gate_total": round((time.perf_counter() - t0) * 1000.0, 2),
        },
    }


# ---------------------------------------------------------------------------
# Gate 4B: 4-Slice 16+32+48+32 -> OIIO Merge -> ReplayEngine (5.3 Comp + AgX)
# ---------------------------------------------------------------------------

def run_gate_4b(blender_bin: str, device: str, work_dir: Path) -> dict[str, Any]:
    t0 = time.perf_counter()
    gate_dir = work_dir / "gate4b_comp"
    direct_dir = gate_dir / "direct"
    final_dir = gate_dir / "final"
    for d in (gate_dir, direct_dir, final_dir):
        d.mkdir(parents=True, exist_ok=True)

    scene_info = must_run_blender(
        blender_bin,
        "golden/scenes.py",
        ["build-gate4b", "--out-dir", str(gate_dir)],
        marker="RAYFLOCK_SCENE_JSON:",
        label="Gate 4B scene builder",
    )
    blend_path = scene_info["blend_path"]
    sentinel_fo_dir = Path(scene_info["sentinel_file_output_dir"])
    seed = scene_info["seed"]
    total_samples = scene_info["total_samples"]

    # 1. Direct 128 spp render (with Glare + compositor_effects + AgX + File Output) via render_frame.py
    direct_png = direct_dir / "direct_agx.png"
    direct_spec = write_spec(
        gate_dir / "spec_direct.json",
        {
            "blend_path": blend_path,
            "output_dir": str(direct_dir),
            "output_path": str(direct_png),
            "engine": "CYCLES",
            "frame_num": 1,
            "seed": seed,
            "total_samples": total_samples,
            "denoise": False,
            "denoise_policy": "PRESERVE_SCENE",
            "output_format": "PNG",
            "color_depth": 8,
        },
    )
    direct_res = must_run_blender(
        blender_bin,
        "runtime/render_frame.py",
        [str(direct_spec), "--device", device],
        marker="RAYFLOCK_RESULT_JSON:",
        label="Gate 4B direct 128spp render_frame.py",
    )
    direct_fo_files = sorted(
        p for p in (direct_dir / "file_outputs").rglob("*") if p.is_file()
    )

    # 2. Four unequal slices (16 + 32 + 48 + 32 = 128 spp) via real render_slice.py
    slice_plan = ((0, 16), (16, 32), (48, 48), (96, 32))
    slices: list[dict[str, Any]] = []
    slice_timings: dict[str, int] = {}
    for start, count in slice_plan:
        slice_path = gate_dir / f"slice_{start}_{count}.exr"
        slice_spec = write_spec(
            gate_dir / f"spec_slice_{start}_{count}.json",
            {
                "blend_path": blend_path,
                "output_dir": str(gate_dir),
                "output_path": str(slice_path),
                "engine": "CYCLES",
                "frame_num": 1,
                "seed": seed,
                "total_samples": total_samples,
                "sample_start": start,
                "sample_count": count,
            },
        )
        res = must_run_blender(
            blender_bin,
            "runtime/render_slice.py",
            [str(slice_spec), "--device", device],
            marker="RAYFLOCK_RESULT_JSON:",
            label=f"Gate 4B slice {start}+{count} render_slice.py",
        )
        slice_timings[f"slice_{start}_{count}"] = res["duration_ms"]
        slices.append({"exr_path": res["output_path"], "sample_start": start, "sample_count": count})

    # 3. Merge 4 slices via real merge_exr_oiio.py
    merged_exr = gate_dir / "merged_128.exr"
    merge_spec = write_spec(
        gate_dir / "spec_merge.json",
        {
            "merged_exr_path": str(merged_exr),
            "output_dir": str(gate_dir),
            "total_samples": total_samples,
            "slices": slices,
        },
    )
    merge_res = must_run_blender(
        blender_bin,
        "finalizer/merge_exr_oiio.py",
        [str(merge_spec), "--device", device],
        marker="RAYFLOCK_MERGE_JSON:",
        label="Gate 4B merge_exr_oiio.py",
    )

    # 4. Finalize via real replay_finalize.py (ReplayEngine -> AgX + Glare + compositor_effects + File Output)
    final_png = final_dir / "replay_agx.png"
    finalize_spec = write_spec(
        gate_dir / "spec_finalize.json",
        {
            "blend_path": blend_path,
            "merged_exr_path": str(merged_exr),
            "output_dir": str(final_dir),
            "sandbox_output_dir": str(final_dir),
            "final_output_path": str(final_png),
            "frame_num": 1,
            "output_format": "PNG",
            "color_depth": 8,
            "denoise_policy": "PRESERVE_SCENE",
            "finalizer_method": "REPLAY_ENGINE",
        },
    )
    fin_res = must_run_blender(
        blender_bin,
        "finalizer/replay_finalize.py",
        [str(finalize_spec), "--device", device],
        marker="RAYFLOCK_FINALIZE_JSON:",
        label="Gate 4B replay_finalize.py",
    )

    # 5. Compare main AgX composite PNG
    main_cmp = must_run_blender(
        blender_bin,
        "golden/metrics.py",
        ["compare-image", "--ref", str(direct_png), "--test", str(final_png)],
        marker="RAYFLOCK_METRICS_JSON:",
        label="Gate 4B compare-image main",
    )
    main_m = main_cmp["metrics"]

    # 6. Verify redirected File Output artifact exists, stays inside sandbox, and matches direct File Output
    replay_fo_files = [Path(p) for p in fin_res.get("file_output_paths", []) if Path(p).is_file()]
    fo_exists = len(direct_fo_files) >= 1 and len(replay_fo_files) >= 1
    fo_redirected_inside_sandbox = bool(replay_fo_files) and all(
        p.resolve().is_relative_to((final_dir / "file_outputs").resolve()) for p in replay_fo_files
    )
    sentinel_untouched = not sentinel_fo_dir.exists() or not any(sentinel_fo_dir.rglob("*"))

    fo_metrics: dict[str, Any] | None = None
    fo_matches = False
    if fo_exists:
        fo_cmp = must_run_blender(
            blender_bin,
            "golden/metrics.py",
            ["compare-image", "--ref", str(direct_fo_files[0]), "--test", str(replay_fo_files[0])],
            marker="RAYFLOCK_METRICS_JSON:",
            label="Gate 4B compare-image File Output",
        )
        fo_metrics = fo_cmp["metrics"]
        fo_matches = (
            fo_metrics["ssim"] >= GATE4B_MIN_SSIM
            and fo_metrics["psnr_db"] >= GATE4B_MIN_PSNR_DB
            and fo_metrics["mean_delta"] < GATE4B_MAX_MEAN_DELTA
        )

    checks: dict[str, bool] = {
        "replay_engine_used": (
            fin_res.get("finalizer_method") == "REPLAY_ENGINE"
            and fin_res.get("fallback_reason") is None
        ),
        "compositor_effects_active": scene_info.get("compositor_effects_count", 0) >= 2,
        "ssim_ge_0_985": main_m["ssim"] >= GATE4B_MIN_SSIM,
        "psnr_ge_34db": main_m["psnr_db"] >= GATE4B_MIN_PSNR_DB,
        "mean_delta_lt_0_005": main_m["mean_delta"] < GATE4B_MAX_MEAN_DELTA,
        "file_output_exists": fo_exists,
        "file_output_redirected_in_sandbox": fo_redirected_inside_sandbox,
        "file_output_sentinel_untouched": sentinel_untouched,
        "file_output_matches_direct": fo_matches,
    }
    passed = all(checks.values())
    return {
        "gate": "4B",
        "name": "4-Slice 16+32+48+32 -> OIIO Merge -> ReplayEngine (5.3 Comp + AgX)",
        "passed": passed,
        "checks": checks,
        "device_backend": direct_res["device_backend"],
        "finalizer_method": fin_res.get("finalizer_method"),
        "fallback_reason": fin_res.get("fallback_reason"),
        "view_transform": scene_info["view_transform"],
        "compositor_effects_count": scene_info["compositor_effects_count"],
        "main_metrics": main_m,
        "file_output_metrics": fo_metrics,
        "file_output_paths": [str(p) for p in replay_fo_files],
        "timings_ms": {
            "direct_128": direct_res["duration_ms"],
            **slice_timings,
            "oiio_merge": merge_res["duration_ms"],
            "replay_finalize": fin_res["duration_ms"],
            "gate_total": round((time.perf_counter() - t0) * 1000.0, 2),
        },
    }


# ---------------------------------------------------------------------------
# Gate 4C: Hardware BLENDER_EEVEE with Hardware GPU Guard Active
# ---------------------------------------------------------------------------

def run_gate_4c(blender_bin: str, device: str, work_dir: Path) -> dict[str, Any]:
    t0 = time.perf_counter()
    gate_dir = work_dir / "gate4c_eevee"
    probe_dir = gate_dir / "probe"
    for d in (gate_dir, probe_dir):
        d.mkdir(parents=True, exist_ok=True)

    # 1. Run real probe_node.py --require-hw-gpu to capture hardware GPU renderer string
    probe_rc, probe_payload, probe_out = run_blender_script(
        blender_bin,
        "runtime/probe_node.py",
        [str(probe_dir), "--device", device, "--require-hw-gpu"],
        marker="RAYFLOCK_PROBE_JSON:",
    )
    if probe_rc == 78:
        raise RuntimeError(
            "probe_node.py exited 78 (software rasterizer / no hardware GPU). "
            "On macOS, run with real Metal GPU access (outside CPU-only sandbox)."
        )
    if probe_rc != 0 or not probe_payload.get("ok"):
        tail = "\n".join(probe_out.splitlines()[-30:])
        raise RuntimeError(f"probe_node.py failed (exit={probe_rc}):\n{tail}")

    verified = probe_payload.get("verified", {})
    gpu_renderer = verified.get("gpu_renderer", "")

    # 2. Build deterministic EEVEE scene (shadow + metallic sphere + emission)
    scene_info = must_run_blender(
        blender_bin,
        "golden/scenes.py",
        ["build-eevee", "--out-dir", str(gate_dir)],
        marker="RAYFLOCK_SCENE_JSON:",
        label="Gate 4C scene builder",
    )

    # 3. Render via real render_frame.py (which calls compat.check_gpu_hardware_guard()!)
    eevee_png = gate_dir / "eevee_metal.png"
    eevee_spec = write_spec(
        gate_dir / "spec_eevee.json",
        {
            "blend_path": scene_info["blend_path"],
            "output_dir": str(gate_dir),
            "output_path": str(eevee_png),
            "engine": "BLENDER_EEVEE",
            "frame_num": 1,
            "total_samples": 32,
            "output_format": "PNG",
            "color_depth": 8,
        },
    )
    render_rc, render_payload, render_out = run_blender_script(
        blender_bin,
        "runtime/render_frame.py",
        [str(eevee_spec), "--device", device],
        marker="RAYFLOCK_RESULT_JSON:",
    )
    if render_rc == 78:
        raise RuntimeError(
            f"EEVEE render_frame.py exited 78 (software rasterizer rejected):\n{render_out[-2000:]}"
        )
    if render_rc != 0 or not render_payload.get("ok"):
        tail = "\n".join(render_out.splitlines()[-30:])
        raise RuntimeError(f"EEVEE render_frame.py failed (exit={render_rc}):\n{tail}")

    # 4. Validate PNG file header & pixel statistics via OIIO
    png_bytes = eevee_png.read_bytes() if eevee_png.is_file() else b""
    inspect = must_run_blender(
        blender_bin,
        "golden/metrics.py",
        ["inspect-image", "--path", str(eevee_png), "--min-width", "320", "--min-height", "240"],
        marker="RAYFLOCK_METRICS_JSON:",
        label="Gate 4C inspect-image",
    )

    checks: dict[str, bool] = {
        "probe_exit_0": probe_rc == 0,
        "hw_gpu_renderer_present": bool(gpu_renderer),
        "not_software_rasterizer": not bool(verified.get("software_rasterizer", True)),
        "eevee_probe_verified": bool(verified.get("eevee_verified", False)),
        "render_exit_0_not_78": render_rc == 0,
        "png_header_and_nonzero": len(png_bytes) > 100 and png_bytes.startswith(b"\x89PNG\r\n\x1a\n"),
        "image_pixels_valid": bool(inspect.get("valid", False)),
    }
    passed = all(checks.values())
    return {
        "gate": "4C",
        "name": "EEVEE Hardware GPU Render (Hardware Guard Active)",
        "passed": passed,
        "checks": checks,
        "gpu_renderer": gpu_renderer,
        "software_rasterizer": bool(verified.get("software_rasterizer", False)),
        "eevee_engine": render_payload.get("device_backend"),
        "render_exit_code": render_rc,
        "output_path": str(eevee_png),
        "file_size_bytes": len(png_bytes),
        "image_stats": inspect["stats"],
        "timings_ms": {
            "render_eevee": render_payload["duration_ms"],
            "gate_total": round((time.perf_counter() - t0) * 1000.0, 2),
        },
    }


# ---------------------------------------------------------------------------
# Gate 4D: 9-Category Asset Closure + Source Deletion + Relocated Render
# ---------------------------------------------------------------------------

def run_gate_4d(blender_bin: str, device: str, work_dir: Path) -> dict[str, Any]:
    t0 = time.perf_counter()
    gate_dir = work_dir / "gate4d_closure"
    src_ocio_dir = gate_dir / "src_project" / "ocio"
    relocated_sandbox = gate_dir / "relocated_sandbox"
    gate_dir.mkdir(parents=True, exist_ok=True)

    # 1. Pre-create custom $OCIO config + real .spi1d LUT so Blender loads it at startup!
    ocio_info = must_run_blender(
        blender_bin,
        "golden/scenes.py",
        ["write-ocio", "--ocio-dir", str(src_ocio_dir)],
        marker="RAYFLOCK_SCENE_JSON:",
        label="Gate 4D write-ocio",
    )
    src_ocio_cfg = ocio_info["ocio_config_path"]

    # 2. Build 3-level linked .blend + Library Override + UDIM 1001/1002 + dirty unsaved
    #    texture, render pre-relocation ground truth, and trace via real asset_tracer/tracer.py!
    build_trace = must_run_blender(
        blender_bin,
        "golden/scenes.py",
        [
            "build-closure-and-trace",
            "--out-dir",
            str(gate_dir),
            "--device",
            device,
            "--samples",
            "32",
        ],
        marker="RAYFLOCK_SCENE_JSON:",
        extra_env={"OCIO": src_ocio_cfg},
        label="Gate 4D build-closure-and-trace",
    )

    src_dir = Path(build_trace["src_dir"])
    pre_png = Path(build_trace["pre_relocation_png"])
    manifest_path = Path(build_trace["manifest_path"])
    blobs_dir = Path(build_trace["blobs_dir"])

    # 3. COMPLETELY DELETE original source directory to prove zero hidden absolute refs!
    shutil.rmtree(src_dir)
    source_deleted = not src_dir.exists()
    if not source_deleted:
        raise RuntimeError(f"Failed to delete source tree: {src_dir}")

    # 4. Materialize relocated sandbox strictly from manifest.json + blobs/ and verify integrity
    reloc_info = must_run_blender(
        blender_bin,
        "golden/scenes.py",
        [
            "materialize-and-verify",
            "--manifest",
            str(manifest_path),
            "--blobs-dir",
            str(blobs_dir),
            "--sandbox-dir",
            str(relocated_sandbox),
            "--deleted-src-dir",
            str(src_dir),
        ],
        marker="RAYFLOCK_SCENE_JSON:",
        label="Gate 4D materialize-and-verify",
    )

    reloc_blend = reloc_info["main_blend"]
    reloc_ocio = reloc_info["ocio_config_path"]

    # 5. Render relocated main.blend via real render_frame.py with relocated OCIO config!
    post_png = gate_dir / "post_relocation.png"
    reloc_spec = write_spec(
        gate_dir / "spec_relocated_render.json",
        {
            "blend_path": reloc_blend,
            "output_dir": str(gate_dir),
            "output_path": str(post_png),
            "engine": "CYCLES",
            "frame_num": 1,
            "seed": build_trace["seed"],
            "total_samples": build_trace["total_samples"],
            "denoise": False,
            "denoise_policy": "RAW_ONLY",
            "output_format": "PNG",
            "color_depth": 8,
        },
    )
    reloc_render = must_run_blender(
        blender_bin,
        "runtime/render_frame.py",
        [str(reloc_spec), "--device", device],
        marker="RAYFLOCK_RESULT_JSON:",
        extra_env={"OCIO": reloc_ocio},
        label="Gate 4D relocated render_frame.py",
    )

    # 6. Quantitative pixel regression check: relocated render vs pre-relocation render
    cmp_res = must_run_blender(
        blender_bin,
        "golden/metrics.py",
        ["compare-image", "--ref", str(pre_png), "--test", str(post_png)],
        marker="RAYFLOCK_METRICS_JSON:",
        label="Gate 4D compare-image",
    )
    m = cmp_res["metrics"]

    checks: dict[str, bool] = {
        "source_tree_deleted": source_deleted,
        "zero_missing_libraries": len(reloc_info.get("missing_libraries", [])) == 0,
        "library_override_intact": bool(reloc_info.get("library_override_intact", False)),
        "udim_1001_and_1002_resolved": (
            bool(reloc_info.get("udim_tiles", {}).get("1001", False))
            and bool(reloc_info.get("udim_tiles", {}).get("1002", False))
        ),
        "dirty_image_extracted_and_resolved": (
            "UnsavedPaint" in build_trace.get("dirty_images_extracted", [])
            and bool(reloc_info.get("dirty_image_resolved", False))
        ),
        "custom_ocio_packaged": build_trace.get("ocio_config_vpath") == "cas/ocio/config.ocio",
        "non_degenerate_render": cmp_res["ref_stats"]["rgb_dynamic_range"] > 0.2,
        "ssim_ge_0_9999": m["ssim"] >= GATE4D_MIN_SSIM,
        "psnr_ge_60db": m["psnr_db"] >= GATE4D_MIN_PSNR_DB,
    }
    passed = all(checks.values())
    return {
        "gate": "4D",
        "name": "Asset Closure (3-Level Linked + Override + UDIM + Dirty + $OCIO) Relocated Render",
        "passed": passed,
        "checks": checks,
        "device_backend": reloc_render["device_backend"],
        "manifest_hash": build_trace["manifest_hash"],
        "manifest_entry_count": build_trace["manifest_entry_count"],
        "categories": build_trace["categories"],
        "dirty_images_extracted": build_trace["dirty_images_extracted"],
        "udim_tiles": reloc_info["udim_tiles"],
        "library_override_intact": reloc_info["library_override_intact"],
        "ocio_config_vpath": build_trace["ocio_config_vpath"],
        "metrics": m,
        "timings_ms": {
            "relocated_render": reloc_render["duration_ms"],
            "gate_total": round((time.perf_counter() - t0) * 1000.0, 2),
        },
    }


def print_human_summary(report: dict[str, Any]) -> None:
    print("=" * 84)
    print(
        f"RayFlock L4 Golden Regression Suite | Device={report['device']} | "
        f"Overall={'PASS' if report['all_passed'] else 'FAIL'} | "
        f"Total={report['total_duration_ms']:.0f} ms"
    )
    print("=" * 84)
    for g in report["gates"]:
        status = "PASS" if g["passed"] else "FAIL"
        print(f"[Gate {g['gate']}] {status:4s} — {g['name']}")
        if g.get("error"):
            print(f"  ERROR       : {g['error']}")
            continue
        if g["gate"] == "4A":
            rgb = g["rgb_display"]
            print(
                f"  RGB Display : SSIM={rgb['ssim']:.6f} (>=0.9999)  "
                f"PSNR={rgb['psnr_db']:.2f} dB (>=60)  |Δμ|={rgb['mean_delta']:.6f}  "
                f"max_diff={rgb['max_abs_diff']:.6f}"
            )
            print(f"  Alpha       : alpha_max_diff={g['alpha_max_diff']:.6g} (<1e-4)")
            for bg_name in ("black", "white", "cyan_magenta"):
                bm = g["alpha_composites"][bg_name]
                print(
                    f"  Alpha[{bg_name:12s}]: SSIM={bm['ssim']:.6f}  "
                    f"PSNR={bm['psnr_db']:.2f} dB  max_diff={bm['max_abs_diff']:.6f}"
                )
        elif g["gate"] == "4B":
            mm = g["main_metrics"]
            print(
                f"  ReplayEngine: method={g['finalizer_method']}  view={g['view_transform']}  "
                f"effects={g['compositor_effects_count']}"
            )
            print(
                f"  Main AgX    : SSIM={mm['ssim']:.6f} (>=0.985)   "
                f"PSNR={mm['psnr_db']:.2f} dB (>=34)  |Δμ|={mm['mean_delta']:.6f} (<0.005)  "
                f"max_diff={mm['max_abs_diff']:.6f}"
            )
            if g.get("file_output_metrics"):
                fm = g["file_output_metrics"]
                print(
                    f"  File Output : SSIM={fm['ssim']:.6f}  PSNR={fm['psnr_db']:.2f} dB  "
                    f"|Δμ|={fm['mean_delta']:.6f}  paths={len(g['file_output_paths'])}"
                )
        elif g["gate"] == "4C":
            st = g["image_stats"]
            print(
                f"  GPU Guard   : renderer={g['gpu_renderer']!r}  "
                f"software_rasterizer={g['software_rasterizer']}  exit={g['render_exit_code']}"
            )
            print(
                f"  Output PNG  : {g['file_size_bytes']} B  "
                f"luma_mean={st['luma_mean']:.4f}  std={st['luma_std']:.4f}  "
                f"range={st['rgb_dynamic_range']:.4f}"
            )
        elif g["gate"] == "4D":
            m = g["metrics"]
            print(
                f"  Closure     : entries={g['manifest_entry_count']}  "
                f"udim={g['udim_tiles']}  override={g['library_override_intact']}  "
                f"dirty={g['dirty_images_extracted']}  ocio={g['ocio_config_vpath']}"
            )
            print(
                f"  Reloc Render: SSIM={m['ssim']:.6f} (>=0.9999)  "
                f"PSNR={m['psnr_db']:.2f} dB (>=60)  |Δμ|={m['mean_delta']:.6f}  "
                f"max_diff={m['max_abs_diff']:.6f}"
            )
        failed_checks = [k for k, v in g["checks"].items() if not v]
        if failed_checks:
            print(f"  FAILED CHECKS: {failed_checks}")
    print("=" * 84)


def parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="RayFlock Real Blender 5.3.1 Golden Regression Suite (Gates 4A–4D)"
    )
    parser.add_argument(
        "--blender",
        default=default_blender_path(),
        help="Path to Blender 5.3.1 executable",
    )
    parser.add_argument(
        "--device",
        default="METAL" if sys.platform == "darwin" else "CPU",
        help="Cycles compute backend (METAL, CUDA, OPTIX, HIP, ONEAPI, CPU)",
    )
    parser.add_argument(
        "--report-out",
        default=None,
        help="Optional path to write full JSON regression report",
    )
    parser.add_argument(
        "--work-dir",
        default=None,
        help="Optional working directory for intermediate scenes/renders",
    )
    parser.add_argument(
        "--keep-artifacts",
        action="store_true",
        help="Do not delete temporary working directory on exit",
    )
    parser.add_argument(
        "--gates",
        default="4a,4b,4c,4d",
        help="Comma-separated gates to execute (default: 4a,4b,4c,4d)",
    )
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(sys.argv[1:] if argv is None else argv)
    blender_bin = str(Path(args.blender))
    if not Path(blender_bin).is_file() and not shutil.which(blender_bin):
        print(f"ERROR: Blender executable not found: {blender_bin}", file=sys.stderr)
        return 2

    device = args.device.upper()
    selected = [g.strip().lower() for g in args.gates.split(",") if g.strip()]
    gate_runners = {
        "4a": run_gate_4a,
        "4b": run_gate_4b,
        "4c": run_gate_4c,
        "4d": run_gate_4d,
    }
    unknown = [g for g in selected if g not in gate_runners]
    if unknown:
        print(f"ERROR: unknown gate(s): {unknown}", file=sys.stderr)
        return 2

    cleanup_tmp = False
    if args.work_dir:
        work_dir = Path(args.work_dir).resolve()
        work_dir.mkdir(parents=True, exist_ok=True)
    else:
        work_dir = Path(tempfile.mkdtemp(prefix="rayflock_golden_")).resolve()
        cleanup_tmp = not args.keep_artifacts

    t_start = time.perf_counter()
    gate_results: list[dict[str, Any]] = []
    fatal_error: str | None = None
    try:
        for key in selected:
            try:
                res = gate_runners[key](blender_bin, device, work_dir)
                gate_results.append(res)
            except Exception as exc:
                gate_results.append({
                    "gate": key.upper(),
                    "name": f"Gate {key.upper()}",
                    "passed": False,
                    "checks": {"execution_succeeded": False},
                    "error": str(exc),
                })
                fatal_error = str(exc)

        all_passed = bool(gate_results) and all(g["passed"] for g in gate_results)
        report = {
            "ok": all_passed,
            "all_passed": all_passed,
            "blender": blender_bin,
            "device": device,
            "work_dir": str(work_dir),
            "gates": gate_results,
            "total_duration_ms": round((time.perf_counter() - t_start) * 1000.0, 2),
        }
        if fatal_error:
            report["last_error"] = fatal_error

        if args.report_out:
            report_path = Path(args.report_out).resolve()
            report_path.parent.mkdir(parents=True, exist_ok=True)
            report_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")

        print_human_summary(report)
        print(GOLDEN_REPORT_MARKER + json.dumps(report), flush=True)
        return 0 if all_passed else 1
    finally:
        if cleanup_tmp:
            shutil.rmtree(work_dir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
