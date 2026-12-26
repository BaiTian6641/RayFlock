# SPDX-License-Identifier: GPL-3.0-or-later
"""Run RENDER_FRAME or a low-sample SCOUT_FRAME at delivery resolution."""

import math
from pathlib import Path
import sys
import time

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from adapters import compat
from runtime import common


def peak_rss_mb():
    if sys.platform == "win32":
        import ctypes
        counters = (ctypes.c_size_t * 12)()
        size = ctypes.sizeof(counters)
        counters[0] = size
        if ctypes.windll.psapi.GetProcessMemoryInfo(-1, counters, size):
            return math.ceil(counters[1] / 2**20)
        return None
    import resource

    peak = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss
    return math.ceil(peak / (2**20 if sys.platform == "darwin" else 1024))


def estimate_vram_mb(scene, backend):
    # Rough working set for admission. The supervisor can replace it with
    # actual device telemetry. Process RSS includes host-only allocations.
    if backend == "CPU":
        return 0
    r = scene.render
    pixels = r.resolution_x * r.resolution_y * (r.resolution_percentage / 100)**2
    meshes = {obj.data for obj in scene.objects if obj.type == "MESH" and not obj.hide_render}
    geometry = sum(32 * len(mesh.vertices) + 48 * len(mesh.loop_triangles) for mesh in meshes)
    import bpy
    textures = sum(img.size[0] * img.size[1] * (16 if img.is_float else 4)
                   for img in bpy.data.images if img.has_data and img.type == "IMAGE")
    return math.ceil((pixels * 64 + geometry + textures) / 2**20)


def main():
    spec = common.read_spec()
    start = time.perf_counter()
    scene = common.load_scene(spec)
    backend = common.select_engine(scene, spec)
    scout = spec.get("kind") == "SCOUT_FRAME" or spec.get("scout", False)
    samples = spec.get("scout_samples", 1) if scout else spec.get("total_samples")
    if scene.render.engine == "CYCLES":
        c = scene.cycles
        denoise = c.use_denoising
        if samples:
            compat.configure_cycles_sampling(scene, spec.get("seed", c.seed), samples,
                                             False, 0, 0, spec.get("sampling_pattern"))
        elif hasattr(c, "use_sample_subset"):
            c.use_sample_subset = False
        c.use_denoising = spec.get("denoise", denoise) and spec.get("denoise_policy") != "RAW_ONLY"
        samples = c.samples
    else:
        if samples:
            scene.eevee.taa_render_samples = samples
        samples = scene.eevee.taa_render_samples
    fmt = spec.get("output_format") or "PNG"
    path = common.output_path(spec, "scout" if scout else f"frame_{scene.frame_current:04}", fmt)
    file_outputs = Path(spec.get("output_dir") or path.parent).absolute() / "file_outputs"
    output_dirs = compat.redirect_file_output_nodes(scene, file_outputs)
    if scout or spec.get("raw"):
        scene.render.use_compositing = False
    compat.set_image_format(scene.render.image_settings, fmt, spec.get("color_depth"),
                            spec.get("exr_codec"), spec.get("quality"))
    with common.atomic_path(path) as temp:
        common.render(scene, temp)
    auxiliary = sorted(str(p) for directory in output_dirs for p in Path(directory).rglob("*")
                       if not p.is_symlink() and p.is_file() and p.stat().st_size > 0)
    return {"output_path": str(path), "file_output_paths": auxiliary,
            "device_backend": backend, "scout": scout,
            "peak_memory_mb": peak_rss_mb(), "peak_vram_mb": estimate_vram_mb(scene, backend),
            "vram_is_estimate": True, "samples_per_sec": samples / (time.perf_counter() - start),
            "duration_ms": common.elapsed_ms(start)}


if __name__ == "__main__":
    common.run_cli("RAYFLOCK_RESULT_JSON:", main)
