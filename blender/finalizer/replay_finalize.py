# SPDX-License-Identifier: GPL-3.0-or-later
"""Finalize a merged_exr_path or the slices in a FinalizeExecSpec in a disposable Blender."""

from pathlib import Path
import shutil
import sys
import time

import bpy

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from adapters import compat
from finalizer import merge_exr_oiio as exr
from runtime import common


def render_passes(specs):
    passes = {}
    for part in specs:
        for channel in part.channelnames:
            key = exr.channel_pass(part, channel)
            passes[key] = passes.get(key, "") + channel.split(".")[-1]
    return passes


class ReplayEngine(bpy.types.RenderEngine):
    bl_idname = "RAYFLOCK_REPLAY"
    bl_label = "RayFlock EXR Replay"
    bl_use_postprocess = True
    path = ""
    passes = {}
    loaded = False

    def update_render_passes(self, scene, view_layer):
        for (layer, name), channels in self.passes.items():
            if layer == view_layer.name:
                kind = "VALUE" if len(channels) == 1 else "VECTOR" if "X" in channels else "COLOR"
                self.register_pass(scene, view_layer, name, len(channels), channels, kind)

    def render(self, depsgraph):
        for (layer, name), channels in self.passes.items():
            if name != "Combined":
                self.add_pass(name, len(channels), channels, layer=layer)
        r = depsgraph.scene.render
        width = r.resolution_x * r.resolution_percentage // 100
        height = r.resolution_y * r.resolution_percentage // 100
        result = self.begin_result(0, 0, width, height)
        try:
            result.load_from_file(self.path)
            ReplayEngine.loaded = True
        finally:
            self.end_result(result)


def replay(scene, path, passes, target):
    ReplayEngine.path = str(path)
    ReplayEngine.passes = passes
    ReplayEngine.loaded = False
    previous = scene.render.engine
    bpy.utils.register_class(ReplayEngine)
    try:
        scene.render.engine = ReplayEngine.bl_idname
        common.render(scene, target)
        # bpy may log a Python engine callback exception without failing the operator.
        if not ReplayEngine.loaded:
            raise RuntimeError("ReplayEngine did not load the EXR")
    finally:
        scene.render.engine = previous
        bpy.utils.unregister_class(ReplayEngine)


def ensure_compositor(scene):
    if not scene.render.use_compositing or not compat.get_compositor_trees(scene):
        if hasattr(scene, "compositor_effects"):
            scene.compositor_effects.clear()
        scene.render.use_compositing = True
        if hasattr(scene, "compositing_node_group"):
            tree = bpy.data.node_groups.new("RayFlock Finish", "CompositorNodeTree")
            scene.compositing_node_group = tree
            tree.interface.new_socket(name="Image", in_out="OUTPUT", socket_type="NodeSocketColor")
            output = tree.nodes.new("NodeGroupOutput")
        else:
            scene.use_nodes = True
            tree = scene.node_tree
            tree.nodes.clear()
            output = tree.nodes.new("CompositorNodeComposite")
        source = tree.nodes.new("CompositorNodeRLayers")
        default_layer = next((layer.name for layer in scene.view_layers if layer.use), "")
        if default_layer:
            source.layer = default_layer
        tree.links.new(source.outputs["Image"], output.inputs["Image"])
    return compat.get_compositor_trees(scene)


def render_sources(scene):
    """Include Group Input for a 5.3 first effect that consumes Combined directly."""
    trees = ensure_compositor(scene)
    first = next((fx.node_group for fx in getattr(scene, "compositor_effects", ())
                  if fx.enable_for_render and fx.node_group), None)
    default = next(layer.name for layer in scene.view_layers if layer.use)
    for tree in trees:
        for node in list(tree.nodes):
            if node.type == "R_LAYERS" and node.scene in (None, scene):
                yield tree, node, node.layer or default
            elif node.type == "GROUP_INPUT" and tree == first:
                yield tree, node, default


def image_source(tree, image, layer):
    node = tree.nodes.new("CompositorNodeImage")
    node.image = image
    if image.type == "MULTILAYER":
        node.layer = layer
    return node


def inject_image(scene, path, target):
    image = bpy.data.images.load(str(path))
    for tree, node, layer in render_sources(scene):
        source = image_source(tree, image, layer)
        for socket in node.outputs:
            if not socket.is_linked or (node.type == "GROUP_INPUT" and socket.name != "Image"):
                continue
            replacement = source.outputs.get(socket.name)
            if replacement is None and socket.name == "Image":
                replacement = source.outputs.get("Combined")
            if replacement is None:
                raise ValueError(f"missing fallback pass {layer}.{socket.name}")
            for link in list(socket.links):
                tree.links.new(replacement, link.to_socket)
    # Blender 5.3 drops the scene effects stack with all layers disabled.
    # Keep a cheap CPU frame as its canvas, injecting the EXR at every source.
    scene.render.engine = "CYCLES"
    scene.cycles.device = "CPU"
    scene.cycles.samples = 1
    scene.cycles.use_denoising = False
    common.render(scene, target)


def denoise(scene, policy, path):
    if policy == "RAW_ONLY":
        scene.render.use_compositing = False
        return
    if policy not in ("UNIFIED_OIDN", "PRESERVE_SCENE"):
        raise ValueError(f"unknown denoise policy {policy}")
    if policy == "PRESERVE_SCENE" and not scene.cycles.use_denoising:
        return
    # Slices have no engine denoising. Replace it once before scene effects.
    # Keep artist denoisers for PRESERVE_SCENE, bypass them for UNIFIED_OIDN.
    image = bpy.data.images.load(str(path))
    if policy == "UNIFIED_OIDN":
        for tree in compat.get_compositor_trees(scene):
            for node in tree.nodes:
                if node.type == "DENOISE":
                    node.mute = True
    for tree, node, layer in render_sources(scene):
        if policy == "PRESERVE_SCENE" and not scene.view_layers[layer].cycles.use_denoising:
            continue
        color = node.outputs.get("Image")
        if color is None or not color.is_linked:
            continue
        targets = [link.to_socket for link in color.links]
        aux = image_source(tree, image, layer)
        oidn = tree.nodes.new("CompositorNodeDenoise")
        compat.configure_denoise_node(oidn)
        tree.links.new(color, oidn.inputs["Image"])
        for name in ("Normal", "Albedo"):
            tree.links.new(aux.outputs["Denoising " + name], oidn.inputs[name])
        for target in targets:
            tree.links.new(oidn.outputs["Image"], target)


def main():
    start = time.perf_counter()
    spec = common.read_spec()
    path = spec.get("merged_exr_path") or spec.get("merged_exr")
    if not path:
        path = common.output_path(spec, "merged", "OPEN_EXR_MULTILAYER", "merged_exr_path")
        exr.merge(spec["slices"], path, spec.get("total_samples"))
    path = Path(path).absolute()
    parts = exr.inspect_exr(path)
    passes = render_passes(parts)
    scene = common.load_scene(spec)
    scene.render.use_sequencer = False
    r = scene.render
    r.resolution_x, r.resolution_y = parts[0].width, parts[0].height
    r.resolution_percentage = 100
    r.use_border = False
    for layer in scene.view_layers:
        if layer.use and (layer.name, "Combined") not in passes:
            raise ValueError(f"missing Combined pass for {layer.name}")
    fmt = spec.get("output_format") or "PNG"
    policy = spec.get("denoise_policy") or "PRESERVE_SCENE"
    key = "final_output_path" if spec.get("final_output_path") else "output_path"
    target = common.output_path(spec, "final", fmt, key)
    root = Path(spec.get("sandbox_output_dir") or spec.get("output_dir") or target.parent)
    dirs = compat.redirect_file_output_nodes(scene, root / "file_outputs")
    compat.set_image_format(r.image_settings, fmt, spec.get("color_depth"),
                            spec.get("exr_codec"), spec.get("quality"))
    denoise(scene, policy, path)
    method = spec.get("finalizer_method", "REPLAY_ENGINE")
    fallback = None
    with common.atomic_path(target) as temp:
        if policy == "RAW_ONLY" and fmt == "OPEN_EXR_MULTILAYER":
            shutil.copyfile(path, temp)
            method = "LINEAR_OIIO"
        elif method == "REPLAY_ENGINE":
            try:
                replay(scene, path, passes, temp)
            except (RuntimeError, AttributeError, TypeError) as error:
                fallback = str(error)
                method = "COMPOSITOR_IMAGE"
        elif method != "COMPOSITOR_IMAGE":
            raise ValueError(f"unknown finalizer method {method}")
        if method == "COMPOSITOR_IMAGE":
            inject_image(scene, path, temp)
    return {"merged_exr_path": str(path), "final_output_path": str(target), "finalizer_method": method,
            "fallback_reason": fallback, "denoise_policy": policy, "duration_ms": common.elapsed_ms(start),
            "file_output_paths": sorted(str(p) for d in dirs for p in Path(d).rglob("*") if p.is_file())}


if __name__ == "__main__":
    common.run_cli("RAYFLOCK_FINALIZE_JSON:", main)
