# SPDX-License-Identifier: GPL-3.0-or-later
"""Map the frozen SessionDiff fields to explicit, main-thread RNA updates."""

import math

import bpy

from adapters import compat


def fields(data, allowed):
    if not isinstance(data, dict) or data.keys() - allowed:
        raise ValueError(f"expected only {sorted(allowed)}")


def number(value):
    if type(value) not in (int, float) or not math.isfinite(value):
        raise ValueError("expected a finite number")
    return value


def integer(value, minimum, maximum):
    if type(value) is not int or not minimum <= value <= maximum:
        raise ValueError(f"expected an integer in [{minimum}, {maximum}]")
    return value


def boolean(value):
    if type(value) is not bool:
        raise ValueError("expected a boolean")
    return value


def vector(value, length):
    if not isinstance(value, list) or len(value) != length:
        raise ValueError(f"expected {length} components")
    return tuple(number(x) for x in value)


def _viewport_camera(scene, template):
    """Dedicated unanimated camera so Follow Viewport never snaps back to animated keyframes."""
    name = "_RayFlockViewportCam"
    cam = scene.objects.get(name)
    if cam is None or cam.type != "CAMERA":
        data = template.data.copy()
        data.animation_data_clear()
        cam = bpy.data.objects.new(name, data)
        scene.collection.objects.link(cam)
    cam.animation_data_clear()
    cam.data.animation_data_clear()
    cam.constraints.clear()
    return cam


def camera_patch(scene, patch):
    fields(patch, {"name", "matrix_world", "is_ortho", "follow_view3d", "sensor_width",
                   "lens_mm", "clip_start", "clip_end", "ortho_scale", "shift_x", "shift_y"})
    camera = scene.objects[patch["name"]] if patch.get("name") else scene.camera
    if camera.type != "CAMERA":
        raise ValueError("camera object required")
    for key, value in patch.items():
        if key == "matrix_world":
            vector(value, 16)
        elif key in ("is_ortho", "follow_view3d"):
            boolean(value)
        elif key != "name":
            number(value)
    return camera


def cas_texture(root, value):
    relative = value.removeprefix("cas://").removeprefix("//cas/").removeprefix("cas/")
    if not relative or "\\" in relative or ":" in relative or any(
            seg in ("", ".", "..") for seg in relative.split("/")):
        raise ValueError("expected a relative CAS texture path")
    path = (root / relative).resolve(strict=True)
    if not path.is_relative_to(root) or not path.is_file():
        raise ValueError("texture escapes CAS")
    return bpy.data.images.load(str(path), check_existing=True)


def shader_update(patch, root):
    fields(patch, {"material_name", "node_name", "input_name", "value"})
    node = bpy.data.materials[patch["material_name"]].node_tree.nodes[patch["node_name"]]
    value = patch["value"]
    if isinstance(value, str):
        if node.type != "TEX_IMAGE" or patch["input_name"] not in ("Image", "image"):
            raise ValueError("only image texture nodes accept CAS paths")
        return node, "image", cas_texture(root, value)
    socket = node.inputs[patch["input_name"]]
    if socket.type == "VALUE":
        value = number(value)
    elif socket.type in ("VECTOR", "RGBA"):
        value = vector(value, len(socket.default_value))
    else:
        raise ValueError("unsupported shader socket")
    return socket, "default_value", value


def world_updates(scene, patch):
    fields(patch, {"strength", "color", "rotation_rad"})
    nodes = scene.world.node_tree.nodes
    if "strength" in patch or "color" in patch:
        background = next((n for n in nodes if n.type == "BACKGROUND"), None)
        if background is None:
            raise ValueError("world strength and color require a Background node")
        if "strength" in patch:
            yield background.inputs["Strength"], "default_value", number(patch["strength"])
        if "color" in patch:
            yield background.inputs["Color"], "default_value", (*vector(patch["color"], 3), 1.0)
    if "rotation_rad" in patch:
        rotation = number(patch["rotation_rad"])
        mapping = next((n for n in nodes if n.type == "MAPPING"), None)
        if mapping:
            socket = mapping.inputs["Rotation"]
            yield socket, "default_value", (*socket.default_value[:2], rotation)
        else:
            env = next((n for n in nodes if n.type == "TEX_ENVIRONMENT"), None)
            if env is None:
                raise ValueError("world rotation requires a Mapping or Environment Texture node")
            yield env.texture_mapping, "rotation", (*env.texture_mapping.rotation[:2], rotation)


def tile_patch(patch):
    fields(patch, {"tile_id", "total_tiles", "x", "y", "width", "height",
                   "canvas_w", "canvas_h", "overscan_px", "worker_slot"})
    canvas_w = integer(patch["canvas_w"], 4, 65535)
    canvas_h = integer(patch["canvas_h"], 4, 65535)
    x = integer(patch.get("x", 0), 0, canvas_w - 1)
    y = integer(patch.get("y", 0), 0, canvas_h - 1)
    width = integer(patch["width"], 1, canvas_w - x)
    height = integer(patch["height"], 1, canvas_h - y)
    return {
        "tile_id": integer(patch.get("tile_id", 0), 0, 65535),
        "total_tiles": integer(patch["total_tiles"], 1, 65535),
        "x": x,
        "y": y,
        "width": width,
        "height": height,
        "canvas_w": canvas_w,
        "canvas_h": canvas_h,
        "overscan_px": integer(patch.get("overscan_px", 0), 0, 256),
        "worker_slot": integer(patch.get("worker_slot", 0), 0, 255),
    }


def apply_diff(scene, diff, root):
    """Validate and resolve all targets before mutating the scene. No RPC-supplied RNA paths."""
    fields(diff, {"session_id", "epoch", "rev", "class", "camera", "lights", "objects",
                  "shader_inputs", "world", "frame", "samples", "progressive", "resolution_x",
                  "resolution_y", "denoise", "manifest_hash", "tile"})
    if diff.get("class", "HOT") not in ("HOT", "WARM"):
        raise ValueError("use resync or restart for structural changes")
    tile = tile_patch(diff["tile"]) if diff.get("tile") is not None else None
    if "progressive" in diff and diff["progressive"] is not None:
        boolean(diff["progressive"])
    changes = []
    camera = camera_patch(scene, diff["camera"]) if "camera" in diff else None
    for light in diff.get("lights", []):
        fields(light, {"name", "matrix_world", "energy", "color", "size"})
        obj = scene.objects[light["name"]]
        if obj.type != "LIGHT":
            raise ValueError("light object required")
        if "matrix_world" in light:
            changes.append((obj, "matrix_world", compat.matrix_world(vector(light["matrix_world"], 16))))
        if "energy" in light:
            changes.append((obj.data, "energy", number(light["energy"])))
        if "color" in light:
            changes.append((obj.data, "color", vector(light["color"], 3)))
        if "size" in light:
            prop = {"AREA": "size", "SUN": "angle"}.get(obj.data.type, "shadow_soft_size")
            changes.append((obj.data, prop, number(light["size"])))
    for transform in diff.get("objects", []):
        fields(transform, {"name", "matrix_world", "hide_render"})
        obj = scene.objects[transform["name"]]
        if "matrix_world" in transform:
            matrix = compat.matrix_world(vector(transform["matrix_world"], 16))
            changes.append((obj, "matrix_world", matrix))
        if "hide_render" in transform:
            changes.append((obj, "hide_render", boolean(transform["hide_render"])))
    for shader in diff.get("shader_inputs", []):
        changes.append(shader_update(shader, root))
    if "world" in diff:
        changes.extend(world_updates(scene, diff["world"]))
    cycles = scene.render.engine == "CYCLES"
    if "samples" in diff:
        owner, key = (scene.cycles, "samples") if cycles else (scene.eevee, "taa_render_samples")
        changes.append((owner, key, integer(diff["samples"], 1, owner.bl_rna.properties[key].hard_max)))
    if "denoise" in diff:
        if not cycles and diff["denoise"]:
            raise ValueError("Cycles denoising requires Cycles")
        changes.append((scene.cycles, "use_denoising", boolean(diff["denoise"])))
    for key in ("resolution_x", "resolution_y"):
        if key in diff:
            changes.append((scene.render, key, integer(diff[key], 4, 65535)))
    if "frame" in diff:
        scene.frame_set(integer(diff["frame"], -1048574, 1048574))
    if camera:
        target_cam = _viewport_camera(scene, camera) if diff["camera"].get("follow_view3d") else camera
        scene.camera = target_cam
        compat.set_camera_projection_from_patch(target_cam, diff["camera"])
    for target, attr, value in changes:
        setattr(target, attr, value)
    return tile
