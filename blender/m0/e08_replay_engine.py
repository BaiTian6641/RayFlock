# SPDX-License-Identifier: GPL-3.0-or-later
# RayFlock M0 Verification: E08/E09 ReplayEngine vs CompositorNodeImage under Blender 5.3.1
# Tests: scene.compositing_node_group + Glare + scene.compositor_effects + AgX + File Output redirection
import json
import math
import os
import sys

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
    out_dir = argv[0] if len(argv) > 0 else "/tmp/rayflock_m0_e08"
    return out_dir


def build_base_scene_with_comp(out_file_dir):
    bpy.ops.wm.read_factory_settings(use_empty=True)
    scene = bpy.context.scene
    scene.render.engine = "CYCLES"
    scene.cycles.device = "CPU"
    scene.cycles.samples = 16
    scene.cycles.seed = 424242
    scene.cycles.use_adaptive_sampling = False
    scene.cycles.use_denoising = False
    scene.render.resolution_x = 256
    scene.render.resolution_y = 192
    scene.render.resolution_percentage = 100
    scene.view_settings.view_transform = "AgX"
    scene.view_settings.look = "None"
    scene.view_settings.exposure = 0.0

    # Emissive bright cube + glossy floor to trigger visible Glare
    bpy.ops.mesh.primitive_plane_add(size=5.0, location=(0, 0, 0))
    bpy.ops.mesh.primitive_cube_add(size=0.8, location=(0, 0, 0.6))
    cube = bpy.context.active_object
    mat = bpy.data.materials.new("BrightMat")
    mat.use_nodes = True
    bsdf = mat.node_tree.nodes.get("Principled BSDF")
    if "Emission Color" in bsdf.inputs:
        bsdf.inputs["Emission Color"].default_value = (1.0, 0.65, 0.2, 1.0)
        bsdf.inputs["Emission Strength"].default_value = 18.0
    cube.data.materials.append(mat)

    cam_data = bpy.data.cameras.new("Cam")
    cam_obj = bpy.data.objects.new("Cam", cam_data)
    scene.collection.objects.link(cam_obj)
    cam_obj.location = (2.4, -2.8, 1.8)
    cam_obj.rotation_euler = (Vector((0, 0, 0.5)) - cam_obj.location).to_track_quat("-Z", "Y").to_euler()
    scene.camera = cam_obj

    # 5.3 Compositor node group with Glare + File Output
    scene.render.use_compositing = True
    ng = bpy.data.node_groups.new("CompGlare", "CompositorNodeTree")
    scene.compositing_node_group = ng
    ng.interface.new_socket(name="Image", in_out="OUTPUT", socket_type="NodeSocketColor")
    rl = ng.nodes.new("CompositorNodeRLayers")
    glare = ng.nodes.new("CompositorNodeGlare")
    # Blender 5.x Glare parameters are inputs
    if "Type" in glare.inputs:
        try:
            glare.inputs["Type"].default_value = "FOG_GLOW"
        except Exception:
            pass
    if "Threshold" in glare.inputs:
        glare.inputs["Threshold"].default_value = 1.0
    if "Strength" in glare.inputs:
        glare.inputs["Strength"].default_value = 0.8

    out = ng.nodes.new("NodeGroupOutput")
    fo = ng.nodes.new("CompositorNodeOutputFile")
    fo.directory = out_file_dir
    fo.file_name = "fo_glare_"
    if hasattr(fo.format, "media_type"):
        fo.format.media_type = "IMAGE"
    fo.format.file_format = "PNG"
    fo.file_output_items.clear()
    fo.file_output_items.new("RGBA", name="GlareOut")
    ng.links.new(rl.outputs["Image"], glare.inputs["Image"])
    ng.links.new(glare.outputs["Image"], out.inputs["Image"])
    ng.links.new(glare.outputs["Image"], fo.inputs["GlareOut"])

    # Also test 5.3 Scene Compositor Effects Stack (adds subtle Hue/Sat/Value effect)
    effects_tested = False
    if hasattr(scene, "compositor_effects"):
        fx_ng = bpy.data.node_groups.new("SceneFXTint", "CompositorNodeTree")
        fx_ng.interface.new_socket(name="Image", in_out="INPUT", socket_type="NodeSocketColor")
        fx_ng.interface.new_socket(name="Image", in_out="OUTPUT", socket_type="NodeSocketColor")
        gi = fx_ng.nodes.new("NodeGroupInput")
        go = fx_ng.nodes.new("NodeGroupOutput")
        bc = fx_ng.nodes.new("CompositorNodeBrightContrast")
        if "Bright" in bc.inputs:
            bc.inputs["Bright"].default_value = 0.05
        if "Contrast" in bc.inputs:
            bc.inputs["Contrast"].default_value = 0.08
        fx_ng.links.new(gi.outputs["Image"], bc.inputs["Image"])
        fx_ng.links.new(bc.outputs["Image"], go.inputs["Image"])

        fx = scene.compositor_effects.new("M0BrightContrast")
        fx.node_group = fx_ng
        fx.enable_for_render = True
        effects_tested = True

    return scene, effects_tested


def load_png_float(path):
    buf = oiio.ImageBuf(path)
    if buf.has_error:
        raise RuntimeError(f"Failed to read {path}: {buf.geterror()}")
    pix = buf.get_pixels(oiio.FLOAT)[:, :, :3]
    return pix.astype(np.float64)


def metrics(a, b):
    mse = float(np.mean((a - b) ** 2))
    psnr = 120.0 if mse <= 1e-18 else 10.0 * math.log10(1.0 / mse)
    max_diff = float(np.max(np.abs(a - b)))
    mean_diff = float(abs(a.mean() - b.mean()))
    return {"psnr_db": round(psnr, 4), "max_abs_diff": round(max_diff, 6), "mean_delta": round(mean_diff, 6)}


class RayFlockM0ReplayEngine(bpy.types.RenderEngine):
    bl_idname = "RAYFLOCK_M0_REPLAY"
    bl_label = "RayFlock M0 Replay"
    bl_use_postprocess = True
    exr_path = ""

    def render(self, depsgraph):
        scene = depsgraph.scene
        scale = scene.render.resolution_percentage / 100.0
        w = int(scene.render.resolution_x * scale)
        h = int(scene.render.resolution_y * scale)
        result = self.begin_result(0, 0, w, h)
        result.load_from_file(self.exr_path)
        self.end_result(result)


def main():
    out_dir = parse_args()
    os.makedirs(out_dir, exist_ok=True)
    fo_direct = os.path.join(out_dir, "fo_direct")
    fo_replay = os.path.join(out_dir, "fo_replay")
    fo_compimg = os.path.join(out_dir, "fo_compimg")
    for d in (fo_direct, fo_replay, fo_compimg):
        os.makedirs(d, exist_ok=True)

    # 1. Build scene and save as reusable .blend
    scene, effects_tested = build_base_scene_with_comp(fo_direct)
    blend_path = os.path.join(out_dir, "e08_scene.blend")
    bpy.ops.wm.save_as_mainfile(filepath=blend_path)

    # 2. Direct ground truth PNG (with Glare + compositor_effects + AgX + FileOutput)
    direct_png = os.path.join(out_dir, "direct_agx.png")
    if hasattr(scene.render.image_settings, "media_type"):
        scene.render.image_settings.media_type = "IMAGE"
    scene.render.image_settings.file_format = "PNG"
    scene.render.image_settings.color_depth = "8"
    scene.render.filepath = direct_png
    bpy.ops.render.render(write_still=True)

    # 3. Raw pre-compositor MultiLayer EXR (simulating merged slice output from Batch Workers)
    bpy.ops.wm.open_mainfile(filepath=blend_path)
    scene = bpy.context.scene
    scene.render.use_compositing = False
    if hasattr(scene.render.image_settings, "media_type"):
        scene.render.image_settings.media_type = "MULTI_LAYER_IMAGE"
    scene.render.image_settings.file_format = "OPEN_EXR_MULTILAYER"
    scene.render.image_settings.color_depth = "32"
    scene.render.image_settings.exr_codec = "ZIP"
    raw_exr = os.path.join(out_dir, "raw_merged.exr")
    scene.render.filepath = raw_exr
    bpy.ops.render.render(write_still=True)

    # 4. Path A: ReplayEngine (RenderResult.load_from_file)
    replay_result = {"ok": False, "error": None}
    replay_png = os.path.join(out_dir, "replay_agx.png")
    try:
        bpy.ops.wm.open_mainfile(filepath=blend_path)
        scene = bpy.context.scene
        for node in scene.compositing_node_group.nodes:
            if node.type == "OUTPUT_FILE":
                node.directory = fo_replay
        RayFlockM0ReplayEngine.exr_path = raw_exr
        bpy.utils.register_class(RayFlockM0ReplayEngine)
        try:
            scene.render.engine = "RAYFLOCK_M0_REPLAY"
            scene.render.image_settings.file_format = "PNG"
            scene.render.image_settings.color_depth = "8"
            scene.render.filepath = replay_png
            bpy.ops.render.render(write_still=True)
        finally:
            bpy.utils.unregister_class(RayFlockM0ReplayEngine)
        direct_arr = load_png_float(direct_png)
        replay_arr = load_png_float(replay_png)
        fo_direct_files = sorted(os.listdir(fo_direct))
        fo_replay_files = sorted(os.listdir(fo_replay))
        replay_result = {
            "ok": True,
            "metrics_vs_direct": metrics(direct_arr, replay_arr),
            "file_output_created": fo_replay_files,
            "file_output_matches_direct": False,
        }
        if fo_direct_files and fo_replay_files:
            fo_m = metrics(
                load_png_float(os.path.join(fo_direct, fo_direct_files[0])),
                load_png_float(os.path.join(fo_replay, fo_replay_files[0])),
            )
            replay_result["file_output_metrics"] = fo_m
            replay_result["file_output_matches_direct"] = fo_m["psnr_db"] >= 55.0
    except Exception as ex:
        replay_result = {"ok": False, "error": repr(ex)}

    # 5. Path B: CompositorNodeImage injection fallback (vl.use = False)
    compimg_result = {"ok": False, "error": None}
    compimg_png = os.path.join(out_dir, "compimg_agx.png")
    try:
        bpy.ops.wm.open_mainfile(filepath=blend_path)
        scene = bpy.context.scene
        ng = scene.compositing_node_group
        img = bpy.data.images.load(raw_exr)
        img_node = ng.nodes.new("CompositorNodeImage")
        img_node.image = img
        for node in list(ng.nodes):
            if node.type == "R_LAYERS":
                for out_sock in node.outputs:
                    if out_sock.is_linked:
                        target_sock = img_node.outputs.get(out_sock.name) or img_node.outputs.get("Combined") or img_node.outputs[0]
                        for link in list(out_sock.links):
                            ng.links.new(target_sock, link.to_socket)
            elif node.type == "OUTPUT_FILE":
                node.directory = fo_compimg
        for vl in scene.view_layers:
            vl.use = False
        scene.render.image_settings.file_format = "PNG"
        scene.render.image_settings.color_depth = "8"
        scene.render.filepath = compimg_png
        bpy.ops.render.render(write_still=True)
        direct_arr = load_png_float(direct_png)
        compimg_arr = load_png_float(compimg_png)
        fo_compimg_files = sorted(os.listdir(fo_compimg))
        compimg_result = {
            "ok": True,
            "metrics_vs_direct": metrics(direct_arr, compimg_arr),
            "file_output_created": fo_compimg_files,
        }
    except Exception as ex:
        compimg_result = {"ok": False, "error": repr(ex)}

    recommended = "REPLAY_ENGINE" if (replay_result.get("ok") and replay_result.get("metrics_vs_direct", {}).get("psnr_db", 0) >= 55.0) else "COMPOSITOR_IMAGE_FALLBACK"
    report = {
        "experiment": "E08_E09_replay_engine_53_compositor_effects",
        "blender_version": list(bpy.app.version),
        "scene_compositor_effects_tested": effects_tested,
        "replay_engine": replay_result,
        "compositor_image_fallback": compimg_result,
        "recommended_default_path": recommended,
    }
    with open(os.path.join(out_dir, "e08_report.json"), "w", encoding="utf-8") as f:
        json.dump(report, f, indent=2)
    print("M0_E08_JSON:" + json.dumps(report))


if __name__ == "__main__":
    main()
