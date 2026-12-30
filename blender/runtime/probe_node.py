# SPDX-License-Identifier: GPL-3.0-or-later
"""blender -b --factory-startup --disable-autoexec -P probe_node.py -- DIR [--device CPU] [--require-hw-gpu]"""

import json
import os
from pathlib import Path
import platform
import subprocess
import sys
import time

import bpy

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from adapters import compat
from runtime import common

PREFIX = "RAYFLOCK_PROBE_JSON:"
GRAPHICS = "RAYFLOCK_GRAPHICS_JSON:"


def micro_render(scene):
    scene.render.resolution_x = scene.render.resolution_y = 32
    scene.render.resolution_percentage = 100
    start = time.perf_counter()
    common.render(scene)
    return common.elapsed_ms(start)


def graphics_child():
    import gpu

    renderer = compat.check_gpu_hardware_guard(False)
    info = {"gpu_renderer": renderer, "software_rasterizer": compat.is_software_renderer(renderer),
            "eevee_verified": False}
    if not renderer:
        info["probe_notes"] = ["No hardware graphics context available"]
    if info["software_rasterizer"]:
        info["probe_notes"] = [f"Software rasterizer: {renderer}"]
    if renderer and not info["software_rasterizer"]:
        info["supports_vulkan"] = gpu.platform.backend_type_get() == "VULKAN"
        scene = bpy.context.scene
        scene.render.engine = compat.get_eevee_engine_id(scene)
        scene.eevee.taa_render_samples = 1
        try:
            info["eevee_ms"] = micro_render(scene)
            info["eevee_verified"] = True
        except RuntimeError as error:
            info["probe_notes"] = [str(error)]
    return info


def probe_graphics(out_dir):
    # Some graphics drivers abort inside gpu.init() before Python can raise an
    # exception. Isolate even the initialization from CPU Cycles admission.
    env = {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")}
    if sys.platform.startswith("linux"):
        env.pop("DISPLAY", None)
        env.pop("WAYLAND_DISPLAY", None)
        env["VK_LOADER_DRIVERS_DISABLE"] = "*lavapipe*,*lvp*,*swrast*"
    command = [bpy.app.binary_path, "--background", "--factory-startup", "--disable-autoexec",
               "--python-exit-code", "1", "--python", os.path.abspath(__file__),
               "--", str(out_dir), "--graphics-child"]
    try:
        child = subprocess.run(command, env=env, capture_output=True, text=True, timeout=120)
        for line in child.stdout.splitlines():
            if line.startswith(GRAPHICS) and not child.returncode:
                return json.loads(line[len(GRAPHICS):])
        reason = f"graphics subprocess exited {child.returncode}"
    except (OSError, subprocess.TimeoutExpired) as error:
        reason = str(error)
    return {"eevee_verified": False, "gpu_renderer": "", "software_rasterizer": False,
            "probe_notes": [reason]}


def probe(args):
    out_dir = Path(args.path).absolute()
    out_dir.mkdir(parents=True, exist_ok=True)
    scene = bpy.context.scene
    version = bpy.app.version
    notes = []
    if version == (5, 3, 0):
        notes.append("Blackwell blocked on Blender 5.3.0 (#166913/#166795)")
    if version[:2] == (4, 2):
        notes.append("Blackwell blocked on Blender 4.2 LTS")
    try:
        import OpenImageIO as oiio
        oiio_version = oiio.VERSION_STRING
    except ImportError:
        oiio_version = None
    prefs = bpy.context.preferences.addons["cycles"].preferences
    prefs.refresh_devices()
    backend = (args.device or "CPU").upper()
    requested = None
    if args.gpu_uuids is not None:
        requested = {item.strip() for item in args.gpu_uuids.split(",") if item.strip()}
    hardware = compat.nvidia_devices(prefs.devices)
    default_vendors = {"CUDA": "NVIDIA", "OPTIX": "NVIDIA", "HIP": "AMD", "ONEAPI": "INTEL", "METAL": "APPLE"}
    backend_counts = {}
    for d in prefs.devices:
        backend_counts[d.type] = backend_counts.get(d.type, 0) + 1
    devices = []
    blocked = []
    for d in prefs.devices:
        info = dict(hardware.get(d.id, {}))
        if "vendor" not in info and d.type in default_vendors:
            info["vendor"] = default_vendors[d.type]
        reason = compat.device_block(d, info)
        matched, _ = compat.match_requested_device(d, info, requested, backend_counts.get(d.type, 0))
        selected = requested is None or (d.type == backend and matched)
        if reason and selected:
            blocked.append(reason)
        devices.append({"uuid": d.id, "name": d.name, "backend": d.type,
                        "enabled": selected and not reason, **info})
    graphics = probe_graphics(out_dir)
    graphics.pop("ok", None)
    notes.extend(graphics.pop("probe_notes", []))
    graphics["cycles_verified"] = False
    try:
        scene.render.engine = "CYCLES"
        if requested is not None and (not requested or backend == "CPU"):
            raise ValueError("GPU UUIDs require a non-empty selection and GPU backend")
        compat.configure_cycles_device(scene, backend, requested)
        scene.cycles.samples = 1
        scene.cycles.use_denoising = False
        graphics["cycles_ms"] = micro_render(scene)
        graphics["cycles_verified"] = True
    except (ValueError, RuntimeError, TypeError) as error:
        notes.append(str(error))
    supported = sorted({"CPU"} | {d["backend"] for d in devices if d["enabled"]})
    runtime = {
        "version": ".".join(map(str, version)), "binary_path": bpy.app.binary_path,
        "supported_backends": supported, "blocked_reason": "; ".join(sorted(set(blocked))),
        "supports_sample_subset": compat.version_family() != "v42" and hasattr(scene.cycles, "use_sample_subset"),
        "has_openimageio": bool(oiio_version),
        "has_replay_engine": ("load_from_file" in bpy.types.RenderResult.bl_rna.functions
                              and hasattr(bpy.types, "RenderEngine")),
    }
    graphics.update(probe_notes=notes, supports_optix="OPTIX" in supported,
                    supports_osl=bool(bpy.app.build_options.cycles_osl) and backend.upper() != "METAL",
                    verified_blender_series=["%d.%d" % version[:2]] if graphics["cycles_verified"] else [])
    return {"hostname": platform.node(), "os": platform.system().lower(), "arch": platform.machine(),
            "cpu_cores": os.cpu_count(), "blender_runtimes": [runtime], "gpu_devices": devices,
            "openimageio_version": oiio_version, "device_backend": backend, "verified": graphics}


if __name__ == "__main__":
    args = common.arguments(probe=True)
    if args.graphics_child:
        common.run_cli(GRAPHICS, graphics_child)
    else:
        report = probe(args)
        verified = report["verified"]
        needs_gpu = args.require_hw_gpu and (not verified["gpu_renderer"] or verified["software_rasterizer"])
        report["ok"] = verified["cycles_verified"] and not needs_gpu
        if args.out:
            out_path = Path(args.out).absolute()
            out_path.parent.mkdir(parents=True, exist_ok=True)
            out_path.write_text(json.dumps(report, indent=2), encoding="utf-8")
        print(PREFIX + json.dumps(report), flush=True)
        if needs_gpu:
            sys.exit(78)
        if not report["ok"]:
            sys.exit(1)
