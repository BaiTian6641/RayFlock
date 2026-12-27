# SPDX-License-Identifier: GPL-3.0-or-later
"""Worker CLI, frozen TaskExecSpec/FinalizeExecSpec fields and local output staging."""

import argparse
from contextlib import contextmanager
import json
import os
from pathlib import Path
import sys
import tempfile
import time
import traceback

import bpy

from adapters import compat


_ACTIVE_RESULT_PATH = None


def arguments(probe=False):
    parser = argparse.ArgumentParser()
    parser.add_argument("path", nargs="?", default="", help="output directory" if probe else "worker JSON spec")
    parser.add_argument("--spec", default="", help="path to worker JSON spec")
    parser.add_argument("--result", default="", help="optional path to write result JSON")
    parser.add_argument("--out", default="", help="optional path to write probe JSON")
    parser.add_argument("--work-dir", default="", help="working directory for probe scratch files")
    parser.add_argument("--frame-addr", default="", help="optional host:port TCP target for RFVF frames")
    parser.add_argument("--frame-mode", default="", help="optional frame transport mode (stdout|tcp|file)")
    parser.add_argument("--device", help="override device_backend, e.g. CPU")
    if probe:
        parser.add_argument("--gpu-uuids", help="comma-separated Cycles device IDs or GPU UUIDs")
        parser.add_argument("--require-hw-gpu", action="store_true")
        parser.add_argument("--graphics-child", action="store_true", help=argparse.SUPPRESS)
    argv = sys.argv[sys.argv.index("--") + 1:] if "--" in sys.argv else []
    args = parser.parse_args(argv)
    if not args.path:
        if probe:
            args.path = args.work_dir or (str(Path(args.out).parent) if args.out else ".")
        else:
            args.path = args.spec
    if not args.path:
        parser.error("missing positional path or --spec/--work-dir")
    return args


def read_spec():
    global _ACTIVE_RESULT_PATH
    args = arguments()
    _ACTIVE_RESULT_PATH = args.result or args.out or None
    with open(args.path, encoding="utf-8") as source:
        raw = json.load(source)
    job = raw.get("job", {})
    task = raw.get("task", {})
    spec = {**job.get("spec", {}), **raw.get("session", {}), **job, **task, **raw}
    spec["device_backend"] = args.device or spec.get("device_backend") or spec.get("device") or "CPU"
    spec["total_samples"] = spec.get("total_samples") or spec.get("samples")
    if args.frame_addr:
        spec["frame_addr"] = args.frame_addr
    if args.frame_mode:
        spec["frame_mode"] = args.frame_mode
    if _ACTIVE_RESULT_PATH:
        spec["_result_path"] = _ACTIVE_RESULT_PATH
    return spec


def _write_result_json(payload):
    if not _ACTIVE_RESULT_PATH:
        return
    target = Path(_ACTIVE_RESULT_PATH).absolute()
    target.parent.mkdir(parents=True, exist_ok=True)
    tmp = target.with_suffix(target.suffix + ".tmp")
    tmp.write_text(json.dumps(payload, indent=2), encoding="utf-8")
    os.replace(tmp, target)


def run_cli(prefix, operation):
    try:
        result = operation()
    except Exception as error:
        traceback.print_exc()
        payload = {"ok": False, "error_class": "FATAL", "error_detail": str(error)}
        _write_result_json(payload)
        print(prefix + json.dumps(payload), flush=True)
        # Blender otherwise exits zero on unhandled Python exceptions.
        sys.exit(1)
    payload = {"ok": True, **result}
    _write_result_json(payload)
    print(prefix + json.dumps(payload), flush=True)


def load_scene(spec):
    compat.version_family()
    if spec.get("blend_path"):
        path = os.path.abspath(spec["blend_path"])
        loaded = bpy.data.filepath
        already_open = bool(loaded) and os.path.exists(loaded) and os.path.exists(path) and os.path.samefile(loaded, path)
        if not already_open:
            use_scripts = bool(spec.get("allow_autoexec", False))
            if "FINISHED" not in bpy.ops.wm.open_mainfile(filepath=path, load_ui=False, use_scripts=use_scripts):
                raise RuntimeError(f"could not open {path}")
    scene = bpy.data.scenes[spec["scene_name"]] if spec.get("scene_name") else bpy.context.scene
    if scene != bpy.context.scene:
        bpy.context.window.scene = scene
    # Cycles and the 5.x compositor have independent device selectors.
    if spec["device_backend"].upper() == "CPU" or spec.get("gpu_uuids") == []:
        for key in ("compositor_device", "compositor_denoise_device"):
            if hasattr(scene.render, key):
                setattr(scene.render, key, "CPU")
        if hasattr(scene.cycles, "denoising_use_gpu"):
            scene.cycles.denoising_use_gpu = False
    frame = spec.get("frame_num", spec.get("frame"))
    if frame is not None:
        scene.frame_set(frame)
    if spec.get("camera_name"):
        scene.camera = scene.objects[spec["camera_name"]]
    if spec.get("view_layer"):
        selected = scene.view_layers[spec["view_layer"]]
        for layer in scene.view_layers:
            layer.use = layer == selected
        bpy.context.window.view_layer = selected
    if spec.get("resolution_x") and spec.get("resolution_y"):
        scene.render.resolution_x = spec["resolution_x"]
        scene.render.resolution_y = spec["resolution_y"]
        scene.render.resolution_percentage = 100
    return scene


def select_engine(scene, spec):
    engine = spec.get("engine") or "CYCLES"
    if engine == "CYCLES":
        scene.render.engine = "CYCLES"
        return compat.configure_cycles_device(
            scene, spec["device_backend"], spec.get("gpu_uuids"),
            spec.get("cpu_thread_limit", spec.get("cpu_threads", 0)))
    if engine not in ("BLENDER_EEVEE", "BLENDER_EEVEE_NEXT"):
        raise ValueError(f"unsupported engine: {engine}")
    compat.check_gpu_hardware_guard()
    scene.render.engine = compat.get_eevee_engine_id(scene)
    return scene.render.engine


def output_path(spec, name, fmt, key="output_path"):
    ext = {"PNG": "png", "WEBP": "webp", "OPEN_EXR": "exr", "OPEN_EXR_MULTILAYER": "exr"}[fmt]
    return Path(spec.get(key) or Path(spec["output_dir"]) / f"{name}.{ext}").absolute()


@contextmanager
def atomic_path(target):
    target = Path(target).absolute()
    target.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=target.parent, prefix=".rayflock-") as staging:
        temp = Path(staging) / target.name
        yield temp
        if not temp.stat().st_size:
            raise RuntimeError("empty output")
        os.replace(temp, target)


def render(scene, target=None):
    if target is not None:
        scene.render.filepath = str(target)
        scene.render.use_file_extension = False
    if "FINISHED" not in bpy.ops.render.render(scene=scene.name, write_still=target is not None):
        raise RuntimeError("render canceled")


def elapsed_ms(start):
    return round((time.perf_counter() - start) * 1000)
