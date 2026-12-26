# SPDX-License-Identifier: GPL-3.0-or-later
"""Render a frozen TaskExecSpec or flat sample_offset/sample_subset_length/total_samples.
Set preview_path and optionally preview_interval_samples for progressive WebP previews.
"""

import json
from pathlib import Path
import sys
import tempfile
import time

import bpy
import numpy as np
import OpenImageIO as oiio

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from adapters import compat
from finalizer import merge_exr_oiio as exr
from runtime import common


def combined_pixels(path):
    """Locate Combined even in legacy single-part EXRs with other passes before it."""
    source = oiio.ImageInput.open(str(path))
    if not source:
        raise OSError(oiio.geterror())
    try:
        for index, part in enumerate(exr.specs_for(source)):
            by_layer = {}
            for ci, channel in enumerate(part.channelnames):
                layer, name = exr.channel_pass(part, channel)
                if name == "Combined":
                    by_layer.setdefault(layer, {})[channel.split(".")[-1]] = ci
            for channels in by_layer.values():
                if all(c in channels for c in "RGBA"):
                    indices = [channels[c] for c in "RGBA"]
                    first = min(indices)
                    data = source.read_image(index, 0, first, max(indices)+1, oiio.FLOAT)
                    if data is None:
                        raise OSError(source.geterror())
                    return data[:, :, [ci-first for ci in indices]]
        raise ValueError("no Combined RGBA pass for preview")
    finally:
        source.close()


def save_preview(scene, path, pixels):
    height, width, _ = pixels.shape
    image = bpy.data.images.new("RayFlock preview", width, height, alpha=True, float_buffer=True)
    try:
        image.alpha_mode = "PREMUL"
        image.pixels.foreach_set(np.ascontiguousarray(pixels[::-1]).reshape(-1))
        settings = scene.render.image_settings
        compat.set_image_format(settings, "WEBP", quality=76)
        with common.atomic_path(path) as temp:
            image.save_render(str(temp), scene=scene)
    finally:
        bpy.data.images.remove(image)
        compat.set_image_format(scene.render.image_settings, "OPEN_EXR_MULTILAYER", 32, "ZIP")


def preview_chunks(scene, spec, path, offset, count, start):
    # Background render() is synchronous. Use adjacent subranges as safe progress
    # points and reduce their full-resolution passes once, at the end.
    interval = spec.get("preview_interval_samples") or count
    if interval <= 0:
        raise ValueError("preview_interval_samples must be positive")
    scene.render.use_persistent_data = True
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=path.parent) as folder:
        slices = []
        average = None
        for done in range(0, count, interval):
            length = min(interval, count - done)
            chunk = Path(folder) / f"{done}.exr"
            scene.cycles.sample_offset = offset + done
            scene.cycles.sample_subset_length = length
            common.render(scene, chunk)
            slices.append(dict(exr_path=chunk, sample_start=offset+done, sample_count=length))
            rgba = combined_pixels(chunk)
            if average is None:
                average = rgba
            else:
                average += (rgba - average) * (length / (done + length))
            save_preview(scene, spec["preview_path"], average)
            print("RAYFLOCK_PROGRESS_JSON:" + json.dumps({
                "task_id": spec.get("task_id"), "lease_generation": spec.get("lease_generation"),
                "samples_done": done+length, "samples_total": count, "preview_path": spec["preview_path"],
                "progress_pct": 100 * (done + length) / count, "elapsed_ms": common.elapsed_ms(start),
            }), flush=True)
        exr.merge(slices, path)


def main():
    spec = common.read_spec()
    scene = common.load_scene(spec)
    scene.render.use_sequencer = False
    if spec.get("engine") and spec["engine"] != "CYCLES":
        raise ValueError("only Cycles supports sample ranges")
    backend = common.select_engine(scene, spec)
    start = time.perf_counter()
    offset = spec.get("sample_offset", spec.get("sample_start", 0))
    count = spec.get("sample_subset_length", spec.get("sample_count"))
    pattern = compat.configure_cycles_sampling(scene, spec["seed"], spec["total_samples"], True,
                                               offset, count, spec.get("sampling_pattern"))
    scene.render.use_compositing = False
    for layer in scene.view_layers:
        if not layer.use:
            continue
        if spec.get("has_cryptomatte") or any(getattr(layer, f"use_pass_cryptomatte_{kind}", False)
                                             for kind in ("object", "material", "asset")):
            raise ValueError("Cryptomatte requires a single full frame")
        layer.use_pass_combined = True
        layer.use_pass_z = True
        layer.use_pass_normal = True
        layer.cycles.denoising_store_passes = True
    fmt = "OPEN_EXR_MULTILAYER"
    compat.set_image_format(scene.render.image_settings, fmt, 32, "ZIP")
    path = common.output_path(spec, f"slice_{offset}_{count}", fmt)
    if spec.get("preview_path"):
        preview_chunks(scene, spec, path, offset, count, start)
    else:
        with common.atomic_path(path) as temp:
            common.render(scene, temp)
    return {"output_path": str(path), "passes": exr.pass_names(exr.inspect_exr(path)),
            "device_backend": backend, "sampling_pattern": pattern, "seed": scene.cycles.seed,
            "total_samples": scene.cycles.samples, "sample_start": offset, "sample_count": count,
            "duration_ms": common.elapsed_ms(start), "samples_per_sec": count/(time.perf_counter()-start)}


if __name__ == "__main__":
    common.run_cli("RAYFLOCK_RESULT_JSON:", main)
