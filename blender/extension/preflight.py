# SPDX-License-Identifier: GPL-3.0-or-later
"""Read-only preflight, portable job descriptions and a disposable snapshot."""

from dataclasses import dataclass
from pathlib import Path

import bpy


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
    dirty = [im.name for im in bpy.data.images
             if im != live_image and im.source != "VIEWER" and im.is_dirty]
    notes = []
    if dirty:
        notes.append("Save or pack modified images before submitting · " + ", ".join(dirty))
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


def _variant(scene, camera, layer, animation):
    if not camera:
        raise ValueError(f"Select a camera in {scene.name}")
    render = scene.render
    samples = scene.cycles.samples if engine(scene) == "CYCLES" else scene.eevee.taa_render_samples
    return {
        "name": f"{scene.name} / {camera.name} / {layer.name}",
        "scene_name": scene.name, "camera_name": camera.name, "view_layer": layer.name,
        "frame_start": scene.frame_start if animation else scene.frame_current,
        "frame_end": scene.frame_end if animation else scene.frame_current,
        "frame_step": scene.frame_step if animation else 1,
        "samples": max(1, samples),
        "resolution_x": max(4, render.resolution_x * render.resolution_percentage // 100),
        "resolution_y": max(4, render.resolution_y * render.resolution_percentage // 100),
    }


def job_request(scene, camera, layer, mode, tier, report):
    spec = _variant(scene, camera, layer, mode == "ANIMATION_POOL")
    name = spec.pop("name")
    cluster = mode == "STILL_CLUSTER_CYCLES"
    if cluster and (engine(scene) != "CYCLES" or report.cryptomatte or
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


def save_snapshot(path):
    result = bpy.ops.wm.save_as_mainfile(filepath=str(path), copy=True,
                                         relative_remap=False, compress=False)
    if "FINISHED" not in result or not Path(path).is_file():
        raise RuntimeError("Could not export a RayFlock snapshot")


def upload_request(folder, notes):
    """Keep project-relative paths intact. The Companion owns hashing and CAS."""
    main = "rayflock_snapshot.blend"
    snapshot = Path(folder) / main
    files = {main: {"virtual_path": main, "local_path": str(snapshot), "category": "blend"}}
    project = Path(bpy.data.filepath).parent.resolve() if bpy.data.filepath else None
    bundled = Path(bpy.utils.system_resource("DATAFILES"))
    runtime_paths = {im.filepath for im in bpy.data.images if getattr(im, "is_runtime_data", False)}
    for path in sorted(set(bpy.utils.blend_paths(packed=False))):
        if not path or path in runtime_paths or Path(path).is_relative_to(bundled):
            continue
        if not path.startswith("//"):
            # Absolute workstation paths cannot be resolved by a portable
            # snapshot. Never silently send an arbitrary file outside the project.
            raise ValueError(f"Pack the asset or make it project-relative · {path}")
        local = Path(bpy.path.abspath(path)).resolve()
        if not project or not local.is_relative_to(project) or not local.is_file():
            raise ValueError(f"Pack or resolve the external asset {path}")
        virtual = local.relative_to(project).as_posix()
        if virtual == main:
            raise ValueError(f"Snapshot name collides with {path}")
        files[virtual] = {"virtual_path": virtual, "local_path": str(local),
                          "category": "linked_blend" if virtual.endswith(".blend") else ""}
    save_snapshot(snapshot)
    return {"main_blend_path": main, "blender_version": version_string(),
            "files": list(files.values()), "preflight_notes": notes}
