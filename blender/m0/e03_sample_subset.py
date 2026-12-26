# SPDX-License-Identifier: GPL-3.0-or-later
# RayFlock M0 Verification: E03/E04 Sample-Range Slicing + OpenImageIO Pass-Aware FP64 Merge
import json
import math
import os
import sys
import time

import bpy
import numpy as np
import OpenImageIO as oiio


def parse_args():
    argv = sys.argv
    if "--" in argv:
        argv = argv[argv.index("--") + 1 :]
    else:
        argv = []
    out_dir = argv[0] if len(argv) > 0 else "/tmp/rayflock_m0_e03"
    device = argv[1] if len(argv) > 1 else "METAL"
    return out_dir, device


def configure_cycles_device(scene, preferred):
    scene.render.engine = "CYCLES"
    prefs = bpy.context.preferences.addons["cycles"].preferences
    used_backend = "CPU"
    used_devices = []
    if preferred != "CPU":
        try:
            prefs.compute_device_type = preferred
            prefs.refresh_devices()
            gpu_devs = [d for d in prefs.devices if d.type == preferred]
            if gpu_devs:
                for d in prefs.devices:
                    d.use = d.type == preferred
                scene.cycles.device = "GPU"
                used_backend = preferred
                used_devices = [d.name for d in gpu_devs]
        except Exception:
            pass
    if used_backend == "CPU":
        scene.cycles.device = "CPU"
        used_devices = ["CPU"]
    return used_backend, used_devices


def build_deterministic_scene(scene):
    bpy.ops.wm.read_factory_settings(use_empty=True)
    scene = bpy.context.scene
    scene.render.engine = "CYCLES"
    scene.render.resolution_x = 320
    scene.render.resolution_y = 240
    scene.render.resolution_percentage = 100
    scene.render.film_transparent = True  # Test premultiplied alpha rigorously

    # World
    world = bpy.data.worlds.new("M0World")
    scene.world = world
    world.use_nodes = True
    bg = world.node_tree.nodes.get("Background")
    if bg:
        bg.inputs[0].default_value = (0.04, 0.05, 0.08, 1.0)
        bg.inputs[1].default_value = 0.6

    # Floor (partial so transparent alpha edge is visible)
    bpy.ops.mesh.primitive_plane_add(size=4.5, location=(0.0, 0.0, 0.0))
    floor = bpy.context.active_object
    mat_floor = bpy.data.materials.new("MatFloor")
    mat_floor.use_nodes = True
    bsdf = mat_floor.node_tree.nodes.get("Principled BSDF")
    bsdf.inputs["Base Color"].default_value = (0.55, 0.52, 0.48, 1.0)
    bsdf.inputs["Roughness"].default_value = 0.45
    floor.data.materials.append(mat_floor)

    # Metallic glossy sphere
    bpy.ops.mesh.primitive_uv_sphere_add(segments=32, ring_count=16, radius=0.65, location=(-0.85, 0.1, 0.65))
    sp1 = bpy.context.active_object
    mat_metal = bpy.data.materials.new("MatMetal")
    mat_metal.use_nodes = True
    bsdf_m = mat_metal.node_tree.nodes.get("Principled BSDF")
    bsdf_m.inputs["Base Color"].default_value = (0.88, 0.62, 0.28, 1.0)
    bsdf_m.inputs["Metallic"].default_value = 0.92
    bsdf_m.inputs["Roughness"].default_value = 0.18
    sp1.data.materials.append(mat_metal)

    # Transmissive glass sphere
    bpy.ops.mesh.primitive_uv_sphere_add(segments=32, ring_count=16, radius=0.55, location=(0.75, -0.25, 0.55))
    sp2 = bpy.context.active_object
    mat_glass = bpy.data.materials.new("MatGlass")
    mat_glass.use_nodes = True
    bsdf_g = mat_glass.node_tree.nodes.get("Principled BSDF")
    bsdf_g.inputs["Base Color"].default_value = (0.85, 0.95, 1.0, 1.0)
    bsdf_g.inputs["Roughness"].default_value = 0.05
    if "Transmission Weight" in bsdf_g.inputs:
        bsdf_g.inputs["Transmission Weight"].default_value = 0.95
    bsdf_g.inputs["IOR"].default_value = 1.45
    sp2.data.materials.append(mat_glass)

    # Emissive accent cube
    bpy.ops.mesh.primitive_cube_add(size=0.4, location=(0.0, 1.1, 0.9))
    cube = bpy.context.active_object
    mat_em = bpy.data.materials.new("MatEmissive")
    mat_em.use_nodes = True
    bsdf_e = mat_em.node_tree.nodes.get("Principled BSDF")
    if "Emission Color" in bsdf_e.inputs:
        bsdf_e.inputs["Emission Color"].default_value = (0.25, 0.65, 1.0, 1.0)
        bsdf_e.inputs["Emission Strength"].default_value = 8.0
    cube.data.materials.append(mat_em)

    # Key area light
    light_data = bpy.data.lights.new("KeyLight", type="AREA")
    light_data.energy = 140.0
    light_data.size = 1.6
    light_data.color = (1.0, 0.94, 0.86)
    light_obj = bpy.data.objects.new("KeyLight", light_data)
    scene.collection.objects.link(light_obj)
    light_obj.location = (2.4, -2.2, 3.0)
    direction = (0.0 - light_obj.location.x, 0.0 - light_obj.location.y, 0.5 - light_obj.location.z)
    from mathutils import Vector
    light_obj.rotation_euler = Vector(direction).to_track_quat("-Z", "Y").to_euler()

    # Camera
    cam_data = bpy.data.cameras.new("MainCam")
    cam_data.lens = 42.0
    cam_obj = bpy.data.objects.new("MainCam", cam_data)
    scene.collection.objects.link(cam_obj)
    cam_obj.location = (0.0, -4.4, 2.0)
    cam_obj.rotation_euler = Vector((0.0, 4.4, -1.45)).to_track_quat("-Z", "Y").to_euler()
    scene.camera = cam_obj

    # Cycles & output settings for exact subset math
    c = scene.cycles
    c.seed = 20260401
    # Blender 5.x uses TABULATED_SOBOL / BLUE_NOISE; Blender 4.x uses SOBOL_BURLEY
    for pat in ("TABULATED_SOBOL", "SOBOL_BURLEY", "BLUE_NOISE"):
        try:
            c.sampling_pattern = pat
            break
        except TypeError:
            continue
    c.use_adaptive_sampling = False
    c.use_denoising = False
    c.max_bounces = 6
    c.diffuse_bounces = 3
    c.glossy_bounces = 3
    c.transmission_bounces = 6
    scene.render.use_compositing = False
    scene.render.use_sequencer = False

    vl = scene.view_layers[0]
    vl.use_pass_z = True
    vl.cycles.denoising_store_passes = True

    if hasattr(scene.render.image_settings, "media_type"):
        scene.render.image_settings.media_type = "MULTI_LAYER_IMAGE"
    scene.render.image_settings.file_format = "OPEN_EXR_MULTILAYER"
    scene.render.image_settings.color_depth = "32"
    scene.render.image_settings.exr_codec = "ZIP"
    return scene


def render_exr(scene, out_path, total_samples, use_subset=False, offset=0, length=0):
    c = scene.cycles
    c.samples = total_samples
    c.use_sample_subset = use_subset
    if use_subset:
        c.sample_offset = offset
        c.sample_subset_length = length
    scene.render.filepath = out_path
    t0 = time.perf_counter()
    bpy.ops.render.render(write_still=True)
    return (time.perf_counter() - t0) * 1000.0


def read_all_subimages(path):
    inp = oiio.ImageInput.open(path)
    if inp is None:
        raise RuntimeError(f"OIIO open failed for {path}: {oiio.geterror()}")
    parts = []
    sub = 0
    try:
        while True:
            spec = oiio.ImageSpec(inp.spec())
            pixels = inp.read_image(oiio.FLOAT).astype(np.float64)
            parts.append((spec, pixels))
            sub += 1
            if not inp.seek_subimage(sub, 0):
                break
    finally:
        inp.close()
    return parts


def merge_exrs_pass_aware(slice_specs, out_path):
    """Pass-aware multi-part OpenEXR FP64 accumulation using OpenImageIO.
    Handles both single-part (Blender 4.x) and multi-part subimage EXR (Blender 5.x).
    slice_specs: list of (exr_path, sample_count)
    """
    total_samples = sum(cnt for _, cnt in slice_specs)
    loaded = [(read_all_subimages(p), cnt) for p, cnt in slice_specs]
    n_sub = len(loaded[0][0])
    out_specs = []
    out_arrays = []
    all_channels = []

    for sub_idx in range(n_sub):
        spec0, pix0 = loaded[0][0][sub_idx]
        ch_names = list(spec0.channelnames)
        all_channels.extend(ch_names)
        acc = np.zeros_like(pix0, dtype=np.float64)
        depth_idx = [
            i for i, name in enumerate(ch_names)
            if name.endswith(".Depth.Z") or name.endswith("Denoising Depth.Z") or name == "Depth.Z" or name.endswith(".Z")
        ]
        for ci in depth_idx:
            acc[:, :, ci] = np.inf

        for parts, cnt in loaded:
            weight = float(cnt) / float(total_samples)
            _, pix = parts[sub_idx]
            for ci in range(len(ch_names)):
                if ci in depth_idx:
                    acc[:, :, ci] = np.minimum(acc[:, :, ci], pix[:, :, ci])
                else:
                    acc[:, :, ci] += weight * pix[:, :, ci]

        out_spec = oiio.ImageSpec(spec0.width, spec0.height, spec0.nchannels, oiio.FLOAT)
        out_spec.channelnames = tuple(ch_names)
        part_name = spec0.get_string_attribute("name", "")
        if part_name:
            out_spec.attribute("name", part_name)
        out_spec.attribute("compression", "zip")
        out_specs.append(out_spec)
        out_arrays.append(np.ascontiguousarray(acc.astype(np.float32)))

    out = oiio.ImageOutput.create(out_path)
    if out is None:
        raise RuntimeError(f"OIIO create failed for {out_path}: {oiio.geterror()}")
    try:
        if len(out_specs) > 1:
            if not out.open(out_path, tuple(out_specs)):
                raise RuntimeError(f"OIIO multi-part open failed: {out.geterror()}")
            for idx, (sp, arr) in enumerate(zip(out_specs, out_arrays)):
                if idx > 0:
                    if not out.open(out_path, sp, "AppendSubimage"):
                        raise RuntimeError(f"OIIO AppendSubimage failed: {out.geterror()}")
                if not out.write_image(arr):
                    raise RuntimeError(f"OIIO write_image failed on subimage {idx}: {out.geterror()}")
        else:
            if not out.open(out_path, out_specs[0]):
                raise RuntimeError(f"OIIO open failed: {out.geterror()}")
            if not out.write_image(out_arrays[0]):
                raise RuntimeError(f"OIIO write_image failed: {out.geterror()}")
    finally:
        out.close()
    return all_channels


def tonemap_srgb(linear_rgb):
    # Simple Reinhard display-referred mapping for Gate 4A/4B perceptual metrics on HDR linear data
    clamped = np.maximum(linear_rgb, 0.0)
    mapped = clamped / (1.0 + clamped)
    srgb = np.where(mapped <= 0.0031308, mapped * 12.92, 1.055 * np.power(mapped, 1.0 / 2.4) - 0.055)
    return np.clip(srgb, 0.0, 1.0)


def compute_psnr(img_a, img_b):
    mse = float(np.mean((img_a.astype(np.float64) - img_b.astype(np.float64)) ** 2))
    if mse <= 1e-18:
        return 120.0
    return 10.0 * math.log10(1.0 / mse)


def compute_ssim(img_a, img_b):
    # Global + 8x8 block windowed SSIM (Wang et al.) using pure NumPy
    a = img_a.astype(np.float64)
    b = img_b.astype(np.float64)
    if a.ndim == 3:
        a = 0.2126 * a[:, :, 0] + 0.7152 * a[:, :, 1] + 0.0722 * a[:, :, 2]
        b = 0.2126 * b[:, :, 0] + 0.7152 * b[:, :, 1] + 0.0722 * b[:, :, 2]
    c1 = (0.01) ** 2
    c2 = (0.03) ** 2
    h, w = a.shape
    bh, bw = h // 8, w // 8
    a_blk = a[: bh * 8, : bw * 8].reshape(bh, 8, bw, 8).transpose(0, 2, 1, 3).reshape(-1, 64)
    b_blk = b[: bh * 8, : bw * 8].reshape(bh, 8, bw, 8).transpose(0, 2, 1, 3).reshape(-1, 64)
    mu_a = a_blk.mean(axis=1)
    mu_b = b_blk.mean(axis=1)
    var_a = a_blk.var(axis=1)
    var_b = b_blk.var(axis=1)
    cov_ab = ((a_blk - mu_a[:, None]) * (b_blk - mu_b[:, None])).mean(axis=1)
    num = (2.0 * mu_a * mu_b + c1) * (2.0 * cov_ab + c2)
    den = (mu_a ** 2 + mu_b ** 2 + c1) * (var_a + var_b + c2)
    return float(np.mean(num / den))


def extract_combined_rgba(exr_path):
    buf = oiio.ImageBuf(exr_path)
    spec = buf.spec()
    names = list(spec.channelnames)
    pix = buf.get_pixels(oiio.FLOAT).astype(np.float64)
    idxs = []
    for suffix in (".Combined.R", ".Combined.G", ".Combined.B", ".Combined.A"):
        matches = [i for i, n in enumerate(names) if n.endswith(suffix)]
        if not matches:
            raise RuntimeError(f"Missing channel {suffix} in {names}")
        idxs.append(matches[0])
    return pix[:, :, idxs], names


def main():
    out_dir, preferred_device = parse_args()
    os.makedirs(out_dir, exist_ok=True)
    scene = build_deterministic_scene(bpy.context.scene)
    backend, devices = configure_cycles_device(scene, preferred_device)

    ref_exr = os.path.join(out_dir, "ref_128.exr")
    s1_exr = os.path.join(out_dir, "slice_0_32.exr")
    s2_exr = os.path.join(out_dir, "slice_32_96.exr")
    merged_exr = os.path.join(out_dir, "merged_128.exr")

    t_ref = render_exr(scene, ref_exr, 128, use_subset=False)
    t_s1 = render_exr(scene, s1_exr, 128, use_subset=True, offset=0, length=32)
    t_s2 = render_exr(scene, s2_exr, 128, use_subset=True, offset=32, length=96)

    t_merge0 = time.perf_counter()
    channels = merge_exrs_pass_aware([(s1_exr, 32), (s2_exr, 96)], merged_exr)
    t_merge = (time.perf_counter() - t_merge0) * 1000.0

    ref_rgba, _ = extract_combined_rgba(ref_exr)
    mrg_rgba, _ = extract_combined_rgba(merged_exr)

    # Display-referred comparison over black, white, and colored backgrounds (premultiplied alpha check)
    bg_tests = {
        "black": np.array([0.0, 0.0, 0.0]),
        "white": np.array([1.0, 1.0, 1.0]),
        "cyan_red": np.array([0.15, 0.75, 0.85]),
    }
    bg_metrics = {}
    for bg_name, bg_col in bg_tests.items():
        ref_comp = tonemap_srgb(ref_rgba[:, :, :3] + (1.0 - ref_rgba[:, :, 3:4]) * bg_col)
        mrg_comp = tonemap_srgb(mrg_rgba[:, :, :3] + (1.0 - mrg_rgba[:, :, 3:4]) * bg_col)
        bg_metrics[bg_name] = {
            "psnr_db": round(compute_psnr(ref_comp, mrg_comp), 4),
            "ssim": round(compute_ssim(ref_comp, mrg_comp), 6),
            "mean_delta": round(float(abs(ref_comp.mean() - mrg_comp.mean())), 6),
            "max_abs_diff": round(float(np.max(np.abs(ref_comp - mrg_comp))), 6),
        }

    ref_srgb = tonemap_srgb(ref_rgba[:, :, :3])
    mrg_srgb = tonemap_srgb(mrg_rgba[:, :, :3])
    alpha_max_diff = float(np.max(np.abs(ref_rgba[:, :, 3] - mrg_rgba[:, :, 3])))

    report = {
        "experiment": "E03_E04_sample_subset_oiio_merge",
        "blender_version": list(bpy.app.version),
        "oiio_version": oiio.__version__,
        "backend": backend,
        "devices": devices,
        "channels": channels,
        "timings_ms": {
            "ref_128": round(t_ref, 2),
            "slice_32": round(t_s1, 2),
            "slice_96": round(t_s2, 2),
            "oiio_merge": round(t_merge, 2),
        },
        "metrics_rgb_display": {
            "psnr_db": round(compute_psnr(ref_srgb, mrg_srgb), 4),
            "ssim": round(compute_ssim(ref_srgb, mrg_srgb), 6),
            "mean_delta": round(float(abs(ref_srgb.mean() - mrg_srgb.mean())), 6),
            "max_abs_diff": round(float(np.max(np.abs(ref_srgb - mrg_srgb))), 6),
        },
        "alpha_max_abs_diff": round(alpha_max_diff, 6),
        "alpha_composites": bg_metrics,
        "gate_4a_pass": bool(compute_ssim(ref_srgb, mrg_srgb) >= 0.9999 and compute_psnr(ref_srgb, mrg_srgb) >= 60.0),
        "gate_4b_pass": bool(compute_ssim(ref_srgb, mrg_srgb) >= 0.985 and compute_psnr(ref_srgb, mrg_srgb) >= 34.0 and abs(ref_srgb.mean() - mrg_srgb.mean()) < 0.005),
        "merged_exr": merged_exr,
    }
    report_path = os.path.join(out_dir, "e03_report.json")
    with open(report_path, "w", encoding="utf-8") as f:
        json.dump(report, f, indent=2)
    print("M0_E03_JSON:" + json.dumps(report))


if __name__ == "__main__":
    main()
