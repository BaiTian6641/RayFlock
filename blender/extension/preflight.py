# SPDX-License-Identifier: GPL-3.0-or-later
"""Read-only preflight, portable job descriptions and a disposable snapshot."""

from dataclasses import dataclass
import importlib.util
import inspect
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time

import bpy

from . import standalone


def version_string():
    return ".".join(map(str, bpy.app.version[:3]))


def engine(scene):
    if scene.render.engine in {"BLENDER_EEVEE_NEXT", "BLENDER_EEVEE"}:
        return "BLENDER_EEVEE"
    if scene.render.engine == "CYCLES":
        return "CYCLES"
    raise ValueError("Select Cycles or EEVEE in Render Properties")


def has_compositor(scene):
    if not scene.render.use_compositing:
        return False
    if hasattr(scene, "compositor_effects"):
        return any(e.enable_for_render for e in scene.compositor_effects)
    if hasattr(scene, "compositing_node_group"):
        return scene.compositing_node_group is not None
    return scene.use_nodes and scene.node_tree is not None


def _uses_osl(scene):
    if getattr(scene.cycles, "shading_system", False):
        return True
    materials = {slot.material for obj in scene.objects for slot in obj.material_slots}
    targets = [scene.world, *materials, *(obj.data for obj in scene.objects if obj.type == "LIGHT")]
    trees = [getattr(owner, "node_tree", None) for owner in targets]
    seen = set()
    while trees:
        tree = trees.pop()
        if not tree or tree in seen:
            continue
        seen.add(tree)
        for node in tree.nodes:
            if node.type == "SCRIPT":
                return True
            if node.type == "GROUP":
                trees.append(node.node_tree)
    return False


@dataclass
class Inspection:
    cryptomatte: bool
    osl: bool
    dirty_images: list
    notes: list


def inspect_scene(scene, live_image=None, version=None):
    version = version or bpy.app.version[:3]
    crypto = any(getattr(layer, "use_pass_cryptomatte_" + kind, False)
                 for layer in scene.view_layers for kind in ("object", "material", "asset"))
    osl = _uses_osl(scene)
    dirty = [im.name for im in standalone.dirty_images() if im != live_image]
    notes = []
    if dirty:
        notes.append("Include unsaved images in snapshot · " + ", ".join(dirty))
    if crypto:
        notes.append("Cryptomatte requires full-frame rendering")
    if osl:
        notes.append("OSL requires a compatible worker and excludes Metal")
    if version < (4, 4, 0):
        notes.append("Blender 4.2–4.3 requires full-frame rendering")
    if version[:2] not in {(4, 5), (5, 2)} and version < (5, 3, 1):
        notes.append("Blackwell requires Blender 4.5 LTS, 5.2 LTS or 5.3.1+")
    if version == (5, 3, 0):
        notes.append("Skip Blender 5.3.0 on Blackwell · #166913 and #166795")
    if version >= (5, 3, 1):
        notes.append("Blackwell with CUDA 13 requires an R580+ driver")
    return Inspection(crypto, osl, dirty, notes)


def render_matrix(scenes):
    for scene in scenes:
        for obj in scene.objects:
            if obj.type == "CAMERA":
                for layer in scene.view_layers:
                    yield scene, obj, layer


def _has_active_vse(scene):
    if not scene.render.use_sequencer:
        return False
    ed = getattr(scene, "sequence_editor", None)
    if not ed:
        return False
    return bool(getattr(ed, "strips_all", None) or getattr(ed, "sequences_all", None))


def _variant(scene, camera, layer, animation):
    if not camera:
        raise ValueError(f"Select a camera in {scene.name}")
    render = scene.render
    samples = scene.cycles.samples if engine(scene) == "CYCLES" else scene.eevee.taa_render_samples
    name = f"{scene.name} / {camera.name} / {layer.name}" if layer else f"{scene.name} / {camera.name}"
    spec = {
        "name": name,
        "scene_name": scene.name, "camera_name": camera.name,
        "frame_start": scene.frame_start if animation else scene.frame_current,
        "frame_end": scene.frame_end if animation else scene.frame_current,
        "frame_step": scene.frame_step if animation else 1,
        "samples": max(1, samples),
        "resolution_x": max(4, render.resolution_x * render.resolution_percentage // 100),
        "resolution_y": max(4, render.resolution_y * render.resolution_percentage // 100),
    }
    if layer is not None:
        spec["view_layer"] = layer.name
    return spec


def job_request(scene, camera, layer, mode, tier, report):
    spec = _variant(scene, camera, layer, mode == "ANIMATION_POOL")
    name = spec.pop("name")
    cluster = mode == "STILL_CLUSTER_CYCLES"
    if cluster and (engine(scene) != "CYCLES" or report.cryptomatte or _has_active_vse(scene) or
                    bpy.app.version < (4, 4, 0) or spec["samples"] < 2):
        mode, cluster = "STILL_SINGLE", False
    fmt = scene.render.image_settings.file_format
    if fmt not in {"PNG", "WEBP", "OPEN_EXR", "OPEN_EXR_MULTILAYER"}:
        raise ValueError(f"Choose PNG, WebP or OpenEXR for {scene.name} instead of {fmt}")
    spec.update(seed=scene.cycles.seed, output_format=fmt, denoise_policy="PRESERVE_SCENE",
                has_cryptomatte=report.cryptomatte, has_compositor=has_compositor(scene),
                prefer_cluster=cluster)
    return {
        "name": name, "mode": mode, "engine": engine(scene), "fidelity_tier": tier,
        "finalizer_profile": "REPLAY_VERIFIED" if cluster else "NATIVE",
        "priority": 50, "blender_version": version_string(), "spec": spec,
        "requires_osl": report.osl, "allow_autoexec": False,
    }


def render_set_request(jobs):
    """CreateRenderSetRequest for a matrix of stills sharing one upload."""
    keys = ("scene_name", "camera_name", "view_layer", "frame_start", "frame_end",
            "frame_step", "samples", "resolution_x", "resolution_y")
    return {"name": bpy.path.display_name_from_filepath(bpy.data.filepath) or "RayFlock",
            "base_job": jobs[0],
            "variants": [{"name": job["name"], **{k: job["spec"][k] for k in keys}}
                         for job in jobs]}


def _tracer_path(scripts_dir):
    for root in (scripts_dir, os.environ.get("RAYFLOCK_BLENDER_SCRIPTS"), Path(__file__).resolve().parents[1]):
        if not root:
            continue
        # Never search relative to a potentially untrusted .blend or working directory.
        directory = Path(root).expanduser()
        if not directory.is_absolute() or str(root).startswith("//"):
            raise ValueError("Choose an absolute, trusted RayFlock scripts directory")
        path = directory / "asset_tracer" / "tracer.py"
        if path.is_file():
            return path.resolve()
    return None


def _load_tracer(path):
    name = __package__ + "._asset_tracer"
    previous = sys.modules.get(name)
    if previous and Path(previous.__file__) == path:
        return previous
    # Switching script directories must also switch the relative helper imports.
    for key in list(sys.modules):
        if key == name or key.startswith(name + "."):
            del sys.modules[key]
    spec = importlib.util.spec_from_file_location(name, path, submodule_search_locations=[str(path.parent)])
    tracer = importlib.util.module_from_spec(spec)
    sys.modules[name] = tracer
    try:
        spec.loader.exec_module(tracer)
    except Exception:
        del sys.modules[name]
        raise
    return tracer


def _run_child(command, env):
    # No pipe backpressure while the timer yields. Closing the task also stops
    # the snapshot writer before TemporaryDirectory removes its staging tree.
    with tempfile.TemporaryFile() as log, subprocess.Popen(
            command, env=env, stdout=log, stderr=subprocess.STDOUT) as process:
        deadline = time.monotonic() + 300
        try:
            while process.poll() is None:
                if time.monotonic() >= deadline:
                    raise TimeoutError("Blender snapshot processing timed out")
                yield
        finally:
            if process.poll() is None:
                process.kill()
        if process.returncode:
            log.seek(max(0, log.tell() - 2048))
            raise RuntimeError("Blender snapshot failed · " + log.read().decode(errors="replace"))


def _traced_request(folder, notes, tracer, report):
    missing = report.get("missing_assets") or report.get("preflight", {}).get("missing_files")
    if missing:
        raise ValueError("Resolve missing assets before submitting · " + ", ".join(missing))
    if not report["ok"] or missing is None:
        raise RuntimeError("RayFlock asset tracing failed")

    manifest = json.loads((folder / "manifest.json").read_text(encoding="utf-8"))
    tracer.validate_manifest(manifest)
    files = []
    for entry in manifest["entries"]:
        # Only the private staging tree is authoritative for local paths. Companion
        # hashes these bytes again and returns the canonical manifest and CAS pins.
        sha = entry["sha256"]
        blob = folder / "blobs" / sha[:2] / sha
        if (not blob.is_file() or blob.resolve() != blob
                or blob.stat().st_size != entry["size_bytes"]):
            raise ValueError(f"Missing or invalid staged asset · {entry['virtual_path']}")
        files.append({"virtual_path": entry["virtual_path"], "category": entry["category"],
                      "local_path": str(blob)})
    request = {"main_blend_path": manifest["main_blend_path"], "files": files,
               "blender_version": manifest["blender_version"],
               "preflight_notes": list(dict.fromkeys([*notes, *manifest.get("preflight_notes", [])]))}
    if manifest.get("ocio_config_path"):
        request["ocio_config_path"] = manifest["ocio_config_path"]
    return request


def prepare_upload(folder, notes, scripts_dir=""):
    folder = Path(folder).resolve()
    path = _tracer_path(scripts_dir)
    if path:
        tracer = _load_tracer(path)
        if "background_runner" in inspect.signature(tracer.trace_current_blend).parameters:
            report = yield from tracer.trace_current_blend(
                folder, in_process=False, smart_unpack=True, background_runner=_run_child)
        else:
            # Older separately installed scripts only offer a blocking entry point.
            report = tracer.trace_current_blend(folder, in_process=False, smart_unpack=True)
        return _traced_request(folder, notes, tracer, report)
    return (yield from standalone.upload_request(folder, notes, version_string(), _run_child))


def upload_request(folder, notes, scripts_dir=""):
    """Synchronous entry point for headless callers without a Blender timer."""
    steps = prepare_upload(folder, notes, scripts_dir)
    while True:
        try:
            next(steps)
        except StopIteration as done:
            return done.value
        time.sleep(0.025)
