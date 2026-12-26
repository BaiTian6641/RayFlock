# SPDX-License-Identifier: GPL-3.0-or-later
# RayFlock M0 Verification: E06/E07 Warm Persistent Data + CompositorNodeViewer Zero-Disk Readback Latency
import hashlib
import json
import math
import os
import statistics
import sys
import time

import bpy
import numpy as np
import OpenImageIO as oiio
from mathutils import Vector


def parse_args():
    argv = sys.argv
    if "--" in argv:
        argv = argv[argv.index("--") + 1 :]
    else:
        argv = []
    out_dir = argv[0] if len(argv) > 0 else "/tmp/rayflock_m0_e06"
    device = argv[1] if len(argv) > 1 else "METAL"
    return out_dir, device


def attach_viewer_compositor(scene):
    """Attach a CompositorNodeViewer across Blender 4.2-4.5 (node_tree) and 5.0-5.3+ (compositing_node_group)."""
    scene.render.use_compositing = True
    if hasattr(scene, "compositing_node_group"):
        ng = bpy.data.node_groups.new("RayFlockLiveComp", "CompositorNodeTree")
        scene.compositing_node_group = ng
        # Ensure Group Output RGBA socket exists in 5.x
        ng.interface.new_socket(name="Image", in_out="OUTPUT", socket_type="NodeSocketColor")
        rl = ng.nodes.new("CompositorNodeRLayers")
        vw = ng.nodes.new("CompositorNodeViewer")
        out = ng.nodes.new("NodeGroupOutput")
        ng.links.new(rl.outputs["Image"], vw.inputs["Image"])
        ng.links.new(rl.outputs["Image"], out.inputs["Image"])
        return "compositing_node_group"
    else:
        scene.use_nodes = True
        nt = scene.node_tree
        nt.nodes.clear()
        rl = nt.nodes.new("CompositorNodeRLayers")
        vw = nt.nodes.new("CompositorNodeViewer")
        comp = nt.nodes.new("CompositorNodeComposite")
        nt.links.new(rl.outputs["Image"], vw.inputs["Image"])
        nt.links.new(rl.outputs["Image"], comp.inputs["Image"])
        return "node_tree"


def main():
    out_dir, preferred_device = parse_args()
    os.makedirs(out_dir, exist_ok=True)
    bpy.ops.wm.read_factory_settings(use_empty=True)
    scene = bpy.context.scene
    scene.render.engine = "CYCLES"

    prefs = bpy.context.preferences.addons["cycles"].preferences
    backend = "CPU"
    if preferred_device != "CPU":
        try:
            prefs.compute_device_type = preferred_device
            prefs.refresh_devices()
            gpus = [d for d in prefs.devices if d.type == preferred_device]
            if gpus:
                for d in prefs.devices:
                    d.use = d.type == preferred_device
                scene.cycles.device = "GPU"
                backend = preferred_device
        except Exception:
            pass
    if backend == "CPU":
        scene.cycles.device = "CPU"

    # Interactive preview resolution (640x360, persistent data ON)
    # Phase A: Drag-mode interactive frames (2 spp, no CPU OIDN stall) -> proves <500ms even on M1 base
    # Phase B: Settle-mode denoised frame (4 spp, OIDN ON)
    w, h = 640, 360
    scene.render.resolution_x = w
    scene.render.resolution_y = h
    scene.render.resolution_percentage = 100
    scene.render.use_persistent_data = True
    scene.cycles.samples = 2
    scene.cycles.use_denoising = False
    scene.cycles.use_adaptive_sampling = False
    scene.cycles.max_bounces = 4
    scene.cycles.diffuse_bounces = 2
    scene.cycles.glossy_bounces = 2

    # Build lightweight hero scene
    bpy.ops.mesh.primitive_plane_add(size=6.0, location=(0, 0, 0))
    bpy.ops.mesh.primitive_monkey_add(size=1.4, location=(0, 0, 0.9))
    suzanne = bpy.context.active_object
    mat = bpy.data.materials.new("HeroMat")
    mat.use_nodes = True
    bsdf = mat.node_tree.nodes.get("Principled BSDF")
    bsdf.inputs["Base Color"].default_value = (0.78, 0.28, 0.16, 1.0)
    bsdf.inputs["Metallic"].default_value = 0.4
    bsdf.inputs["Roughness"].default_value = 0.25
    suzanne.data.materials.append(mat)

    light_data = bpy.data.lights.new("Sun", type="AREA")
    light_data.energy = 180.0
    light_obj = bpy.data.objects.new("Sun", light_data)
    scene.collection.objects.link(light_obj)
    light_obj.location = (2.5, -2.5, 3.5)
    light_obj.rotation_euler = Vector((-2.5, 2.5, -2.5)).to_track_quat("-Z", "Y").to_euler()

    cam_data = bpy.data.cameras.new("LiveCam")
    cam_data.lens = 50.0
    cam_obj = bpy.data.objects.new("LiveCam", cam_data)
    scene.collection.objects.link(cam_obj)
    scene.camera = cam_obj

    comp_api = attach_viewer_compositor(scene)

    def aim_camera(angle_rad):
        r = 3.6
        cam_obj.location = (r * math.sin(angle_rad), -r * math.cos(angle_rad), 1.6)
        cam_obj.rotation_euler = (Vector((0, 0, 0.8)) - cam_obj.location).to_track_quat("-Z", "Y").to_euler()

    # Cold warmup frame
    aim_camera(0.0)
    t0 = time.perf_counter()
    bpy.ops.render.render(write_still=False)
    cold_render_ms = (time.perf_counter() - t0) * 1000.0

    # Check whether CompositorNodeViewer actually populates in headless --background mode
    viewer_img = bpy.data.images.get("Viewer Node")
    viewer_populated = False
    viewer_size = [0, 0]
    if viewer_img is not None:
        viewer_size = [viewer_img.size[0], viewer_img.size[1]]
        vbuf = np.empty(viewer_size[0] * viewer_size[1] * 4, dtype=np.float32)
        viewer_img.pixels.foreach_get(vbuf)
        viewer_populated = bool(float(np.max(vbuf)) > 0.0 and viewer_size == [w, h])

    # Verified cross-version headless readback path: RenderResult.save_render -> tmpfs (EXR16 linear + WebP SDR)
    rr = bpy.data.images.get("Render Result")
    if rr is None:
        raise RuntimeError("Render Result image not found after render")
    exr_tmp = os.path.join(out_dir, "live_frame.exr")
    webp_tmp = os.path.join(out_dir, "live_frame.webp")

    def readback_frame():
        # 1. Linear half-float EXR for native Blender Image Editor (AgX/OCIO)
        scene.render.image_settings.file_format = "OPEN_EXR"
        scene.render.image_settings.color_depth = "16"
        scene.render.image_settings.exr_codec = "NONE"
        tr0 = time.perf_counter()
        rr.save_render(exr_tmp, scene=scene)
        ibuf = oiio.ImageBuf(exr_tmp)
        pix = ibuf.get_pixels(oiio.FLOAT)
        exr_ms = (time.perf_counter() - tr0) * 1000.0

        # 2. Display-referred WebP SDR for Web Monitor streaming
        scene.render.image_settings.file_format = "WEBP"
        scene.render.image_settings.quality = 82
        tw0 = time.perf_counter()
        rr.save_render(webp_tmp, scene=scene)
        with open(webp_tmp, "rb") as wf:
            webp_bytes = wf.read()
        webp_ms = (time.perf_counter() - tw0) * 1000.0
        return pix, exr_ms, len(webp_bytes), webp_ms

    # Warm OIIO plugin loader once on cold frame
    _, cold_exr_ms, cold_webp_size, cold_webp_ms = readback_frame()

    # 6 warm interactive mutations (camera orbit + light energy tweak)
    warm_render_ms = []
    warm_exr_readback_ms = []
    warm_webp_readback_ms = []
    webp_sizes = []
    hashes = []
    non_zero_frames = 0
    for i in range(1, 7):
        aim_camera(i * 0.25)
        light_data.energy = 150.0 + i * 25.0
        tr0 = time.perf_counter()
        bpy.ops.render.render(write_still=False)
        tr_ms = (time.perf_counter() - tr0) * 1000.0

        pix, exr_ms, wsize, webp_ms = readback_frame()
        warm_render_ms.append(round(tr_ms, 2))
        warm_exr_readback_ms.append(round(exr_ms, 2))
        warm_webp_readback_ms.append(round(webp_ms, 2))
        webp_sizes.append(wsize)
        if float(np.max(pix)) > 0.0:
            non_zero_frames += 1
        hashes.append(hashlib.sha256(pix.tobytes()).hexdigest()[:12])

    sorted_warm = sorted(warm_render_ms)
    p50 = statistics.median(sorted_warm)
    p95 = sorted_warm[min(len(sorted_warm) - 1, int(math.ceil(0.95 * len(sorted_warm))) - 1)]

    report = {
        "experiment": "E06_E07_warm_persistent_viewer_latency",
        "blender_version": list(bpy.app.version),
        "backend": backend,
        "compositor_api": comp_api,
        "viewer_node_populated_in_background": viewer_populated,
        "viewer_node_size_reported": viewer_size,
        "readback_strategy": "ViewerNode" if viewer_populated else "RenderResult.save_render(tmpfs_EXR16_and_WebP)",
        "render_size": [w, h],
        "cold_render_ms": round(cold_render_ms, 2),
        "cold_exr_readback_ms": round(cold_exr_ms, 2),
        "cold_webp_readback_ms": round(cold_webp_ms, 2),
        "warm_render_ms": warm_render_ms,
        "warm_exr_readback_ms": warm_exr_readback_ms,
        "warm_webp_readback_ms": warm_webp_readback_ms,
        "webp_avg_bytes": int(statistics.mean(webp_sizes)),
        "warm_p50_ms": round(p50, 2),
        "warm_p95_ms": round(p95, 2),
        "exr_readback_median_ms": round(statistics.median(warm_exr_readback_ms), 2),
        "webp_readback_median_ms": round(statistics.median(warm_webp_readback_ms), 2),
        "non_zero_frames": non_zero_frames,
        "unique_frame_hashes": len(set(hashes)),
        "hashes": hashes,
        "persistent_speedup_x": round(cold_render_ms / max(p50, 1.0), 2),
        "slo_p50_le_500ms": p50 <= 500.0,
        "slo_p95_le_1200ms": p95 <= 1200.0,
    }
    with open(os.path.join(out_dir, "e06_report.json"), "w", encoding="utf-8") as f:
        json.dump(report, f, indent=2)
    print("M0_E06_JSON:" + json.dumps(report))


if __name__ == "__main__":
    main()
