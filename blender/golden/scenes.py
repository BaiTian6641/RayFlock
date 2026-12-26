# SPDX-License-Identifier: GPL-3.0-or-later
"""Deterministic procedural golden scene builders for RayFlock Wave-3 Stream M (Gates 4A–4D).

Scenes built:
1. scene_gate4a_alpha: Transparent-film Cycles scene with metallic sphere, glass
   transmissive sphere, glossy floor, bright emissive box, area lights, and full
   multi-part passes (Combined, Depth, Normal, Denoising passes).
2. scene_gate4b_comp: Cycles scene with Blender 5.3 scene.compositing_node_group
   (CompositorNodeGlare + CompositorNodeOutputFile with media_type='IMAGE' and
   file_output_items), Blender 5.3 scene.compositor_effects stack, and AgX view
   transform.
3. scene_eevee_metal: BLENDER_EEVEE hardware-accelerated scene with cast shadow,
   metallic sphere, and bright emission.
4. scene_asset_closure: 3-level linked .blend DAG (main -> lib_asset -> lib_mat) +
   Library Override + UDIM 1001/1002 + dirty unsaved texture + custom $OCIO config
   with real .spi1d LUT; renders pre-relocation ground truth and traces via
   blender/asset_tracer/tracer.py.
"""

from __future__ import annotations

import argparse
import json
import math
import os
from pathlib import Path
import sys
from typing import Any

import bmesh
import bpy
from mathutils import Vector
import numpy as np

sys.dont_write_bytecode = True
_BLENDER_DIR = Path(__file__).resolve().parents[1]
if str(_BLENDER_DIR) not in sys.path:
    sys.path.insert(0, str(_BLENDER_DIR))

from adapters import compat
from asset_tracer import tracer
from runtime import common

SCENE_JSON_MARKER = "RAYFLOCK_SCENE_JSON:"


def _aim_object(obj: bpy.types.Object, target: tuple[float, float, float]) -> None:
    direction = Vector(target) - obj.location
    obj.rotation_euler = direction.to_track_quat("-Z", "Y").to_euler()


def _smooth_mesh(obj: bpy.types.Object) -> None:
    if obj.type != "MESH":
        return
    for poly in obj.data.polygons:
        poly.use_smooth = True


def _set_input(bsdf: bpy.types.Node, name: str, value: Any) -> None:
    sock = bsdf.inputs.get(name)
    if sock is not None:
        sock.default_value = value


def _make_principled_material(
    name: str,
    *,
    base_color: tuple[float, float, float, float] = (0.7, 0.7, 0.7, 1.0),
    metallic: float = 0.0,
    roughness: float = 0.5,
    transmission: float = 0.0,
    ior: float = 1.45,
    emission_color: tuple[float, float, float, float] | None = None,
    emission_strength: float = 0.0,
) -> bpy.types.Material:
    mat = bpy.data.materials.new(name)
    if mat.node_tree is None and hasattr(mat, "use_nodes"):
        mat.use_nodes = True
    bsdf = mat.node_tree.nodes.get("Principled BSDF") or mat.node_tree.nodes.new(
        "ShaderNodeBsdfPrincipled"
    )
    _set_input(bsdf, "Base Color", base_color)
    _set_input(bsdf, "Metallic", metallic)
    _set_input(bsdf, "Roughness", roughness)
    _set_input(bsdf, "IOR", ior)
    if transmission > 0.0:
        _set_input(bsdf, "Transmission Weight", transmission)
    if emission_color is not None and emission_strength > 0.0:
        _set_input(bsdf, "Emission Color", emission_color)
        _set_input(bsdf, "Emission Strength", emission_strength)
    return mat


def _set_world_background(
    scene: bpy.types.Scene,
    name: str,
    color: tuple[float, float, float, float],
    strength: float,
) -> None:
    world = bpy.data.worlds.new(name)
    scene.world = world
    if world.node_tree is None and hasattr(world, "use_nodes"):
        world.use_nodes = True
    bg = world.node_tree.nodes.get("Background")
    if bg is not None:
        bg.inputs[0].default_value = color
        bg.inputs[1].default_value = strength


def _add_area_light(
    scene: bpy.types.Scene,
    name: str,
    *,
    location: tuple[float, float, float],
    target: tuple[float, float, float],
    energy: float,
    size: float,
    color: tuple[float, float, float] = (1.0, 1.0, 1.0),
) -> bpy.types.Object:
    ldata = bpy.data.lights.new(name, type="AREA")
    ldata.energy = energy
    ldata.size = size
    ldata.color = color
    lobj = bpy.data.objects.new(name, ldata)
    scene.collection.objects.link(lobj)
    lobj.location = location
    _aim_object(lobj, target)
    return lobj


def _add_camera(
    scene: bpy.types.Scene,
    name: str,
    *,
    location: tuple[float, float, float],
    target: tuple[float, float, float],
    lens: float = 42.0,
) -> bpy.types.Object:
    cdata = bpy.data.cameras.new(name)
    cdata.lens = lens
    cobj = bpy.data.objects.new(name, cdata)
    scene.collection.objects.link(cobj)
    cobj.location = location
    _aim_object(cobj, target)
    scene.camera = cobj
    return cobj


def _enable_full_multipart_passes(scene: bpy.types.Scene) -> None:
    for vl in scene.view_layers:
        if not vl.use:
            continue
        vl.use_pass_combined = True
        vl.use_pass_z = True
        vl.use_pass_normal = True
        vl.cycles.denoising_store_passes = True


# ---------------------------------------------------------------------------
# Scene 1: Gate 4A — Transparent-film Cycles Premultiplied Alpha + Sample-Range
# ---------------------------------------------------------------------------

def build_scene_gate4a_alpha(out_dir: Path) -> dict[str, Any]:
    out_dir = Path(out_dir).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    blend_path = out_dir / "scene_gate4a_alpha.blend"

    bpy.ops.wm.read_factory_settings(use_empty=True)
    scene = bpy.context.scene
    scene.render.engine = "CYCLES"
    scene.render.resolution_x = 320
    scene.render.resolution_y = 240
    scene.render.resolution_percentage = 100
    scene.render.film_transparent = True
    scene.render.use_compositing = False
    scene.render.use_sequencer = False

    _set_world_background(scene, "Gate4AWorld", (0.04, 0.05, 0.09, 1.0), 0.7)

    # Glossy partial floor (leaves transparent border & partial anti-aliased edges)
    bpy.ops.mesh.primitive_plane_add(size=4.0, location=(0.0, 0.0, 0.0))
    floor = bpy.context.active_object
    floor.name = "GlossyFloor"
    floor.data.materials.append(
        _make_principled_material(
            "MatGlossyFloor",
            base_color=(0.48, 0.45, 0.42, 1.0),
            metallic=0.10,
            roughness=0.22,
        )
    )

    # Metallic sphere
    bpy.ops.mesh.primitive_uv_sphere_add(
        segments=40, ring_count=20, radius=0.65, location=(-0.88, 0.05, 0.65)
    )
    metal_sp = bpy.context.active_object
    metal_sp.name = "MetallicSphere"
    _smooth_mesh(metal_sp)
    metal_sp.data.materials.append(
        _make_principled_material(
            "MatMetallicSphere",
            base_color=(0.90, 0.63, 0.28, 1.0),
            metallic=0.94,
            roughness=0.16,
        )
    )

    # Transmissive glass sphere (partially sits against transparent backdrop)
    bpy.ops.mesh.primitive_uv_sphere_add(
        segments=40, ring_count=20, radius=0.60, location=(0.82, -0.20, 0.60)
    )
    glass_sp = bpy.context.active_object
    glass_sp.name = "GlassSphere"
    _smooth_mesh(glass_sp)
    glass_sp.data.materials.append(
        _make_principled_material(
            "MatGlassSphere",
            base_color=(0.86, 0.96, 1.0, 1.0),
            metallic=0.0,
            roughness=0.04,
            transmission=0.95,
            ior=1.45,
        )
    )

    # Bright emissive box (HDR > 1.0 values + glossy reflections)
    bpy.ops.mesh.primitive_cube_add(size=0.46, location=(0.0, 1.05, 1.05))
    em_box = bpy.context.active_object
    em_box.name = "EmissiveBox"
    em_box.rotation_euler = (0.25, 0.35, 0.5)
    em_box.data.materials.append(
        _make_principled_material(
            "MatEmissiveBox",
            base_color=(0.25, 0.72, 1.0, 1.0),
            roughness=0.25,
            emission_color=(0.25, 0.72, 1.0, 1.0),
            emission_strength=10.0,
        )
    )

    # Area lights
    _add_area_light(
        scene,
        "KeyAreaLight",
        location=(2.5, -2.2, 3.1),
        target=(0.0, 0.0, 0.55),
        energy=150.0,
        size=1.6,
        color=(1.0, 0.94, 0.86),
    )
    _add_area_light(
        scene,
        "RimAreaLight",
        location=(-2.6, 1.8, 2.2),
        target=(0.0, 0.0, 0.6),
        energy=65.0,
        size=1.3,
        color=(0.75, 0.88, 1.0),
    )

    # Camera framed so transparent sky & floor edges appear clearly
    _add_camera(
        scene,
        "MainCam",
        location=(0.0, -4.55, 2.05),
        target=(0.0, 0.0, 0.62),
        lens=38.0,
    )

    # Cycles settings for exact sample-range math
    pattern = compat.configure_cycles_sampling(scene, 20260401, 128, False, 0, 0)
    c = scene.cycles
    c.max_bounces = 6
    c.diffuse_bounces = 3
    c.glossy_bounces = 3
    c.transmission_bounces = 6
    _enable_full_multipart_passes(scene)
    compat.set_image_format(scene.render.image_settings, "OPEN_EXR_MULTILAYER", 32, "ZIP")

    bpy.ops.wm.save_as_mainfile(filepath=str(blend_path), compress=False)
    return {
        "ok": True,
        "scene": "scene_gate4a_alpha",
        "blend_path": str(blend_path),
        "seed": 20260401,
        "total_samples": 128,
        "sampling_pattern": pattern,
        "resolution": [320, 240],
        "film_transparent": True,
    }


# ---------------------------------------------------------------------------
# Scene 2: Gate 4B — Blender 5.3 Compositor + Glare + compositor_effects + AgX
# ---------------------------------------------------------------------------

def build_scene_gate4b_comp(out_dir: Path) -> dict[str, Any]:
    out_dir = Path(out_dir).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    blend_path = out_dir / "scene_gate4b_comp.blend"
    sentinel_fo_dir = out_dir / "unredirected_file_output_sentinel"

    bpy.ops.wm.read_factory_settings(use_empty=True)
    scene = bpy.context.scene
    scene.render.engine = "CYCLES"
    scene.render.resolution_x = 320
    scene.render.resolution_y = 240
    scene.render.resolution_percentage = 100
    scene.render.film_transparent = False
    scene.render.use_sequencer = False
    if hasattr(scene.render, "compositor_device"):
        scene.render.compositor_device = "CPU"

    scene.view_settings.view_transform = "AgX"
    scene.view_settings.look = "None"
    scene.view_settings.exposure = 0.0

    _set_world_background(scene, "Gate4BWorld", (0.03, 0.04, 0.07, 1.0), 0.5)

    # Glossy floor catching emissive glare reflections
    bpy.ops.mesh.primitive_plane_add(size=7.0, location=(0.0, 0.0, 0.0))
    floor = bpy.context.active_object
    floor.name = "CompFloor"
    floor.data.materials.append(
        _make_principled_material(
            "MatCompFloor",
            base_color=(0.30, 0.32, 0.36, 1.0),
            metallic=0.15,
            roughness=0.24,
        )
    )

    # Bright warm emissive hero cube (triggers strong Fog Glow Glare)
    bpy.ops.mesh.primitive_cube_add(size=0.75, location=(-0.75, 0.15, 0.60))
    hero_em = bpy.context.active_object
    hero_em.name = "WarmBeacon"
    hero_em.rotation_euler = (0.15, 0.2, 0.45)
    hero_em.data.materials.append(
        _make_principled_material(
            "MatWarmBeacon",
            base_color=(1.0, 0.62, 0.18, 1.0),
            roughness=0.2,
            emission_color=(1.0, 0.62, 0.18, 1.0),
            emission_strength=18.0,
        )
    )

    # Metallic sphere between beacons
    bpy.ops.mesh.primitive_uv_sphere_add(
        segments=40, ring_count=20, radius=0.58, location=(0.15, -0.35, 0.58)
    )
    chrome_sp = bpy.context.active_object
    chrome_sp.name = "ChromeSphere"
    _smooth_mesh(chrome_sp)
    chrome_sp.data.materials.append(
        _make_principled_material(
            "MatChromeSphere",
            base_color=(0.92, 0.90, 0.88, 1.0),
            metallic=0.95,
            roughness=0.14,
        )
    )

    # Cool cyan emissive accent pillar
    bpy.ops.mesh.primitive_cylinder_add(
        vertices=32, radius=0.24, depth=1.25, location=(1.05, 0.45, 0.625)
    )
    cool_em = bpy.context.active_object
    cool_em.name = "CyanPillar"
    _smooth_mesh(cool_em)
    cool_em.data.materials.append(
        _make_principled_material(
            "MatCyanPillar",
            base_color=(0.18, 0.78, 1.0, 1.0),
            roughness=0.25,
            emission_color=(0.18, 0.78, 1.0, 1.0),
            emission_strength=14.0,
        )
    )

    _add_area_light(
        scene,
        "CompKeyLight",
        location=(2.2, -2.5, 2.8),
        target=(0.0, 0.0, 0.55),
        energy=110.0,
        size=1.8,
        color=(1.0, 0.96, 0.90),
    )
    _add_camera(
        scene,
        "CompCam",
        location=(0.15, -4.1, 1.75),
        target=(0.1, 0.1, 0.58),
        lens=40.0,
    )

    # Cycles settings (128 spp across 4 unequal slices: 16 + 32 + 48 + 32)
    pattern = compat.configure_cycles_sampling(scene, 20260402, 128, False, 0, 0)
    c = scene.cycles
    c.max_bounces = 6
    c.diffuse_bounces = 3
    c.glossy_bounces = 3
    _enable_full_multipart_passes(scene)

    # Blender 5.3 scene.compositing_node_group: Glare + File Output (media_type='IMAGE' + file_output_items)
    scene.render.use_compositing = True
    comp_ng = bpy.data.node_groups.new("Gate4BGlareComp", "CompositorNodeTree")
    scene.compositing_node_group = comp_ng
    comp_ng.interface.new_socket(name="Image", in_out="OUTPUT", socket_type="NodeSocketColor")

    rl = comp_ng.nodes.new("CompositorNodeRLayers")
    glare = comp_ng.nodes.new("CompositorNodeGlare")
    if "Type" in glare.inputs:
        for glare_type in ("FOG_GLOW", "Fog Glow"):
            try:
                glare.inputs["Type"].default_value = glare_type
                break
            except TypeError:
                continue
    if "Threshold" in glare.inputs:
        glare.inputs["Threshold"].default_value = 0.8
    if "Strength" in glare.inputs:
        glare.inputs["Strength"].default_value = 0.85

    out_node = comp_ng.nodes.new("NodeGroupOutput")

    fo = comp_ng.nodes.new("CompositorNodeOutputFile")
    fo.directory = str(sentinel_fo_dir) + os.sep
    fo.file_name = "gate4b_glare_"
    if hasattr(fo.format, "media_type"):
        fo.format.media_type = "IMAGE"
    fo.format.file_format = "PNG"
    fo.format.color_depth = "8"
    fo.file_output_items.clear()
    fo.file_output_items.new("RGBA", name="GlareOut")

    comp_ng.links.new(rl.outputs["Image"], glare.inputs["Image"])
    comp_ng.links.new(glare.outputs["Image"], out_node.inputs["Image"])
    comp_ng.links.new(glare.outputs["Image"], fo.inputs["GlareOut"])

    # Blender 5.3 scene.compositor_effects stack: append second post-grade effect
    if not hasattr(scene, "compositor_effects"):
        raise RuntimeError("Expected Blender 5.3+ scene.compositor_effects API")
    fx_ng = bpy.data.node_groups.new("Gate4BEffectsGrade", "CompositorNodeTree")
    fx_ng.interface.new_socket(name="Image", in_out="INPUT", socket_type="NodeSocketColor")
    fx_ng.interface.new_socket(name="Image", in_out="OUTPUT", socket_type="NodeSocketColor")
    gi = fx_ng.nodes.new("NodeGroupInput")
    go = fx_ng.nodes.new("NodeGroupOutput")
    bc = fx_ng.nodes.new("CompositorNodeBrightContrast")
    if "Bright" in bc.inputs:
        bc.inputs["Bright"].default_value = 0.06
    if "Contrast" in bc.inputs:
        bc.inputs["Contrast"].default_value = 0.10
    fx_ng.links.new(gi.outputs["Image"], bc.inputs["Image"])
    fx_ng.links.new(bc.outputs["Image"], go.inputs["Image"])

    fx_slot = scene.compositor_effects.new("Gate4BGrade")
    fx_slot.node_group = fx_ng
    fx_slot.enable_for_render = True
    effects_count = len(scene.compositor_effects)
    if effects_count < 2:
        raise RuntimeError(f"Expected >=2 compositor_effects entries, got {effects_count}")

    compat.set_image_format(scene.render.image_settings, "PNG", 8)
    bpy.ops.wm.save_as_mainfile(filepath=str(blend_path), compress=False)
    return {
        "ok": True,
        "scene": "scene_gate4b_comp",
        "blend_path": str(blend_path),
        "sentinel_file_output_dir": str(sentinel_fo_dir),
        "seed": 20260402,
        "total_samples": 128,
        "sampling_pattern": pattern,
        "view_transform": scene.view_settings.view_transform,
        "compositor_effects_count": effects_count,
        "resolution": [320, 240],
    }


# ---------------------------------------------------------------------------
# Scene 3: Gate 4C — Hardware BLENDER_EEVEE (Shadow + Metallic Sphere + Emission)
# ---------------------------------------------------------------------------

def build_scene_eevee_metal(out_dir: Path) -> dict[str, Any]:
    out_dir = Path(out_dir).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    blend_path = out_dir / "scene_eevee_metal.blend"

    bpy.ops.wm.read_factory_settings(use_empty=True)
    scene = bpy.context.scene
    eevee_id = compat.get_eevee_engine_id(scene)
    scene.render.engine = eevee_id
    scene.render.resolution_x = 320
    scene.render.resolution_y = 240
    scene.render.resolution_percentage = 100
    scene.render.use_compositing = False
    scene.render.use_sequencer = False
    scene.eevee.taa_render_samples = 32
    if hasattr(scene.eevee, "use_shadows"):
        scene.eevee.use_shadows = True

    scene.view_settings.view_transform = "AgX"
    scene.view_settings.look = "None"
    _set_world_background(scene, "EeveeWorld", (0.14, 0.19, 0.28, 1.0), 0.9)

    # Ground plane receiving shadow
    bpy.ops.mesh.primitive_plane_add(size=10.0, location=(0.0, 0.0, 0.0))
    ground = bpy.context.active_object
    ground.name = "ShadowFloor"
    ground.data.materials.append(
        _make_principled_material(
            "MatShadowFloor",
            base_color=(0.62, 0.60, 0.57, 1.0),
            metallic=0.0,
            roughness=0.55,
        )
    )

    # Metallic sphere casting crisp shadow
    bpy.ops.mesh.primitive_uv_sphere_add(
        segments=48, ring_count=24, radius=0.72, location=(-0.72, 0.0, 0.72)
    )
    metal_sp = bpy.context.active_object
    metal_sp.name = "EeveeMetallicSphere"
    _smooth_mesh(metal_sp)
    metal_sp.data.materials.append(
        _make_principled_material(
            "MatEeveeMetal",
            base_color=(0.90, 0.72, 0.34, 1.0),
            metallic=0.95,
            roughness=0.12,
        )
    )

    # Bright emissive beacon cube
    bpy.ops.mesh.primitive_cube_add(size=0.62, location=(0.92, 0.25, 0.58))
    em_cube = bpy.context.active_object
    em_cube.name = "EeveeEmissionCube"
    em_cube.rotation_euler = (0.12, 0.22, 0.42)
    em_cube.data.materials.append(
        _make_principled_material(
            "MatEeveeEmission",
            base_color=(0.20, 0.85, 1.0, 1.0),
            roughness=0.2,
            emission_color=(0.20, 0.85, 1.0, 1.0),
            emission_strength=12.0,
        )
    )

    # Directional Sun light for clear cast shadows + Area fill light
    sun_data = bpy.data.lights.new("EeveeSun", type="SUN")
    sun_data.energy = 5.0
    sun_data.angle = 0.04
    sun_data.color = (1.0, 0.96, 0.88)
    if hasattr(sun_data, "use_shadow"):
        sun_data.use_shadow = True
    sun_obj = bpy.data.objects.new("EeveeSun", sun_data)
    scene.collection.objects.link(sun_obj)
    sun_obj.location = (3.5, -2.5, 4.0)
    _aim_object(sun_obj, (0.0, 0.0, 0.5))

    _add_area_light(
        scene,
        "EeveeFill",
        location=(-2.8, -2.4, 2.5),
        target=(0.0, 0.0, 0.5),
        energy=55.0,
        size=1.8,
        color=(0.80, 0.90, 1.0),
    )
    _add_camera(
        scene,
        "EeveeCam",
        location=(0.15, -4.4, 2.05),
        target=(0.05, 0.0, 0.55),
        lens=38.0,
    )

    compat.set_image_format(scene.render.image_settings, "PNG", 8)
    bpy.ops.wm.save_as_mainfile(filepath=str(blend_path), compress=False)
    return {
        "ok": True,
        "scene": "scene_eevee_metal",
        "blend_path": str(blend_path),
        "engine": eevee_id,
        "resolution": [320, 240],
        "taa_render_samples": 32,
    }


# ---------------------------------------------------------------------------
# Scene 4: Gate 4D — Multi-Level Linked .blend + Override + UDIM + Dirty + $OCIO
# ---------------------------------------------------------------------------

def write_custom_ocio_config(ocio_dir: Path) -> Path:
    """Create a valid self-contained OCIO v2 config with a real non-linear .spi1d LUT."""
    ocio_dir = Path(ocio_dir).resolve()
    luts_dir = ocio_dir / "luts"
    luts_dir.mkdir(parents=True, exist_ok=True)

    # Real 256-entry 1D LUT implementing a warm studio filmic-sRGB tone curve
    lut_len = 256
    entries: list[str] = []
    for i in range(lut_len):
        x = i / float(lut_len - 1)
        # Smooth filmic rolloff + sRGB transfer so LUT impact is unmistakable
        mapped = (1.15 * x) / (1.0 + 0.15 * x)
        if mapped <= 0.0031308:
            y = mapped * 12.92
        else:
            y = 1.055 * (mapped ** (1.0 / 2.4)) - 0.055
        y = max(0.0, min(1.0, y))
        entries.append(f" {y:.8f}")

    lut_path = luts_dir / "studio_srgb.spi1d"
    lut_path.write_text(
        "\n".join([
            "Version 1",
            "From 0.0 1.0",
            f"Length {lut_len}",
            "Components 1",
            "{",
            *entries,
            "}",
            "",
        ]),
        encoding="utf-8",
    )

    cfg_path = ocio_dir / "config.ocio"
    cfg_path.write_text(
        "\n".join([
            "ocio_profile_version: 2",
            "search_path: luts",
            "roles:",
            "  default: linear",
            "  scene_linear: linear",
            "  reference: linear",
            "  data: raw",
            "  color_picking: sRGB",
            "  texture_paint: sRGB",
            "  matte_paint: sRGB",
            "  compositing_log: linear",
            "  color_timing: sRGB",
            "displays:",
            "  sRGB:",
            "    - !<View> {name: RayFlockStudio, colorspace: sRGB_studio}",
            "    - !<View> {name: Standard, colorspace: sRGB}",
            "active_displays: [sRGB]",
            "active_views: [RayFlockStudio, Standard]",
            "colorspaces:",
            "  - !<ColorSpace>",
            "    name: linear",
            "    family: linear",
            "  - !<ColorSpace>",
            "    name: raw",
            "    isdata: true",
            "  - !<ColorSpace>",
            "    name: sRGB",
            "    from_scene_reference: !<FileTransform> {src: studio_srgb.spi1d}",
            "  - !<ColorSpace>",
            "    name: sRGB_studio",
            "    from_scene_reference: !<GroupTransform>",
            "      children:",
            "        - !<MatrixTransform> {matrix: [1.04, 0.0, 0.0, 0.0, 0.0, 1.0, 0.0, 0.0, 0.0, 0.0, 0.95, 0.0, 0.0, 0.0, 0.0, 1.0]}",
            "        - !<FileTransform> {src: studio_srgb.spi1d}",
            "",
        ]),
        encoding="utf-8",
    )
    return cfg_path


def _write_pattern_png(
    filepath: Path,
    color_a: tuple[float, float, float, float],
    color_b: tuple[float, float, float, float],
    size: int = 64,
    stripe_px: int = 8,
) -> None:
    arr = np.zeros((size, size, 4), dtype=np.float32)
    yy, xx = np.indices((size, size))
    mask = ((xx // stripe_px + yy // stripe_px) % 2) == 0
    arr[mask] = np.array(color_a, dtype=np.float32)
    arr[~mask] = np.array(color_b, dtype=np.float32)

    img = bpy.data.images.new("__golden_tmp_png__", width=size, height=size, alpha=True)
    try:
        img.pixels.foreach_set(arr.reshape(-1))
        img.filepath_raw = str(filepath)
        img.file_format = "PNG"
        img.save()
    finally:
        bpy.data.images.remove(img)


def _create_udim_two_tile_mesh(name: str) -> bpy.types.Object:
    """Create a 3D slab whose front face maps left half -> UDIM 1001 and right half -> UDIM 1002."""
    mesh = bpy.data.meshes.new(name + "Mesh")
    bm = bmesh.new()
    uv_layer = bm.loops.layers.uv.new("UVMap")

    # Left half: x in [-0.75, 0.0], z in [0.0, 1.15], front at y = -0.18, back at y = +0.18
    # Right half: x in [0.0, 0.75], z in [0.0, 1.15]
    xs = (-0.75, 0.0, 0.75)
    ys = (-0.18, 0.18)
    zs = (0.0, 1.15)

    # Create 2 boxes side-by-side in one mesh so each half has clean UVs inside its UDIM tile
    for tile_idx, (x0, x1) in enumerate(((xs[0], xs[1]), (xs[1], xs[2]))):
        u_offset = float(tile_idx)  # 0.0 -> tile 1001, 1.0 -> tile 1002
        v000 = bm.verts.new((x0, ys[0], zs[0]))
        v100 = bm.verts.new((x1, ys[0], zs[0]))
        v101 = bm.verts.new((x1, ys[0], zs[1]))
        v001 = bm.verts.new((x0, ys[0], zs[1]))
        v010 = bm.verts.new((x0, ys[1], zs[0]))
        v110 = bm.verts.new((x1, ys[1], zs[0]))
        v111 = bm.verts.new((x1, ys[1], zs[1]))
        v011 = bm.verts.new((x0, ys[1], zs[1]))

        faces_spec = [
            (v000, v100, v101, v001),  # Front (-Y, facing camera)
            (v110, v010, v011, v111),  # Back (+Y)
            (v001, v101, v111, v011),  # Top (+Z)
            (v010, v110, v100, v000),  # Bottom (-Z)
            (v010, v000, v001, v011),  # Left (-X)
            (v100, v110, v111, v101),  # Right (+X)
        ]
        uv_quad = [
            (u_offset + 0.08, 0.08),
            (u_offset + 0.92, 0.08),
            (u_offset + 0.92, 0.92),
            (u_offset + 0.08, 0.92),
        ]
        for fverts in faces_spec:
            face = bm.faces.new(fverts)
            for loop, uv in zip(face.loops, uv_quad):
                loop[uv_layer].uv = uv

    bmesh.ops.recalc_face_normals(bm, faces=bm.faces)
    bm.to_mesh(mesh)
    bm.free()

    obj = bpy.data.objects.new(name, mesh)
    bpy.context.scene.collection.objects.link(obj)
    return obj


def build_closure_and_trace(
    out_dir: Path,
    device: str,
    samples: int = 32,
) -> dict[str, Any]:
    """Build Scene 4 inside src_project, render pre-relocation PNG, and trace via tracer.py.

    MUST be invoked with OCIO=<out_dir>/src_project/ocio/config.ocio already set in the
    Blender process environment so Blender activates the custom OCIO config at startup.
    """
    out_dir = Path(out_dir).resolve()
    src_dir = out_dir / "src_project"
    tex_dir = src_dir / "textures"
    lib_dir = src_dir / "libs"
    ocio_dir = src_dir / "ocio"
    stage_dir = out_dir / "cas_stage"
    for d in (tex_dir, lib_dir, ocio_dir, stage_dir):
        d.mkdir(parents=True, exist_ok=True)

    ocio_cfg = ocio_dir / "config.ocio"
    if not ocio_cfg.is_file():
        raise FileNotFoundError(
            f"Expected custom OCIO config pre-created at {ocio_cfg} before Blender startup"
        )
    env_ocio = os.environ.get("OCIO", "")
    if Path(env_ocio).resolve() != ocio_cfg.resolve():
        raise RuntimeError(
            f"Blender must be started with OCIO={ocio_cfg}, got OCIO={env_ocio!r}"
        )

    # 1. Create UDIM 1001 & 1002 source textures
    bpy.ops.wm.read_factory_settings(use_empty=True)
    udim_1001 = tex_dir / "albedo.1001.png"
    udim_1002 = tex_dir / "albedo.1002.png"
    _write_pattern_png(udim_1001, (0.90, 0.22, 0.12, 1.0), (0.95, 0.78, 0.20, 1.0))
    _write_pattern_png(udim_1002, (0.12, 0.35, 0.92, 1.0), (0.20, 0.85, 0.88, 1.0))

    # 2. Level-3 Leaf Library: lib_mat.blend referencing UDIM 1001/1002 via relative // path
    bpy.ops.wm.read_factory_settings(use_empty=True)
    lib_mat_path = lib_dir / "lib_mat.blend"
    bpy.ops.wm.save_as_mainfile(filepath=str(lib_mat_path), compress=False)
    mat = bpy.data.materials.new("LibUDIMMat")
    mat.use_fake_user = True
    if mat.node_tree is None and hasattr(mat, "use_nodes"):
        mat.use_nodes = True
    nt = mat.node_tree
    bsdf = nt.nodes.get("Principled BSDF") or nt.nodes.new("ShaderNodeBsdfPrincipled")
    _set_input(bsdf, "Roughness", 0.35)
    tex_node = nt.nodes.new("ShaderNodeTexImage")
    udim_img = bpy.data.images.load(str(udim_1001))
    udim_img.filepath = "//../textures/albedo.1001.png"
    udim_img.source = "TILED"
    udim_img.tiles.new(1002)
    tex_node.image = udim_img
    nt.links.new(tex_node.outputs["Color"], bsdf.inputs["Base Color"])
    bpy.ops.wm.save_as_mainfile(filepath=str(lib_mat_path), compress=False)

    # 3. Level-2 Intermediate Library: lib_asset.blend linking LibUDIMMat onto 2-tile UDIM HeroAsset
    bpy.ops.wm.read_factory_settings(use_empty=True)
    lib_asset_path = lib_dir / "lib_asset.blend"
    bpy.ops.wm.save_as_mainfile(filepath=str(lib_asset_path), compress=False)
    with bpy.data.libraries.load(str(lib_mat_path), link=True, relative=True) as (_df, dt):
        dt.materials = ["LibUDIMMat"]
    hero_obj = _create_udim_two_tile_mesh("HeroAsset")
    hero_obj.location = (0.0, 0.0, 0.0)
    hero_obj.data.materials.append(bpy.data.materials["LibUDIMMat"])
    bpy.ops.wm.save_as_mainfile(filepath=str(lib_asset_path), compress=False)

    # 4. Level-1 Main Scene: main.blend linking HeroAsset + Library Override + Dirty Unsaved Texture
    bpy.ops.wm.read_factory_settings(use_empty=True)
    main_blend = src_dir / "main.blend"
    bpy.ops.wm.save_as_mainfile(filepath=str(main_blend), compress=False)

    scene = bpy.context.scene
    scene.render.engine = "CYCLES"
    scene.render.resolution_x = 320
    scene.render.resolution_y = 240
    scene.render.resolution_percentage = 100
    scene.render.use_compositing = False
    scene.render.use_sequencer = False
    scene.display_settings.display_device = "sRGB"
    scene.view_settings.view_transform = "RayFlockStudio"

    _set_world_background(scene, "ClosureWorld", (0.08, 0.10, 0.14, 1.0), 0.7)

    # Link HeroAsset from lib_asset.blend and apply Library Override to transform
    with bpy.data.libraries.load(str(lib_asset_path), link=True, relative=True) as (_df, dt):
        dt.objects = ["HeroAsset"]
    linked_hero = bpy.data.objects["HeroAsset"]
    scene.collection.objects.link(linked_hero)
    override_hero = linked_hero.override_create(remap_local_usages=True)
    override_hero.location = (-0.85, 0.0, 0.08)
    override_hero.rotation_euler = (0.0, 0.0, 0.18)

    # Floor plane
    bpy.ops.mesh.primitive_plane_add(size=8.0, location=(0.0, 0.0, 0.0))
    floor = bpy.context.active_object
    floor.name = "ClosureFloor"
    floor.data.materials.append(
        _make_principled_material(
            "MatClosureFloor",
            base_color=(0.35, 0.36, 0.38, 1.0),
            roughness=0.45,
        )
    )

    # Second hero cube carrying the dirty unsaved texture (must be visibly rendered!)
    bpy.ops.mesh.primitive_cube_add(size=1.05, location=(0.95, 0.0, 0.56))
    dirty_cube = bpy.context.active_object
    dirty_cube.name = "DirtyCanvasCube"
    dirty_cube.rotation_euler = (0.0, 0.0, -0.22)
    dirty_mat = bpy.data.materials.new("DirtyPaintMat")
    if dirty_mat.node_tree is None and hasattr(dirty_mat, "use_nodes"):
        dirty_mat.use_nodes = True
    dirty_nt = dirty_mat.node_tree
    dirty_bsdf = dirty_nt.nodes.get("Principled BSDF") or dirty_nt.nodes.new(
        "ShaderNodeBsdfPrincipled"
    )
    _set_input(dirty_bsdf, "Roughness", 0.32)
    dirty_tex_node = dirty_nt.nodes.new("ShaderNodeTexImage")
    dirty_nt.links.new(dirty_tex_node.outputs["Color"], dirty_bsdf.inputs["Base Color"])
    dirty_cube.data.materials.append(dirty_mat)

    _add_area_light(
        scene,
        "ClosureKeyLight",
        location=(2.2, -3.2, 3.0),
        target=(0.0, 0.0, 0.55),
        energy=180.0,
        size=2.0,
        color=(1.0, 0.98, 0.94),
    )
    _add_area_light(
        scene,
        "ClosureFillLight",
        location=(-2.6, -2.5, 2.0),
        target=(0.0, 0.0, 0.55),
        energy=70.0,
        size=1.8,
        color=(0.85, 0.92, 1.0),
    )
    _add_camera(
        scene,
        "ClosureCam",
        location=(0.0, -4.35, 1.60),
        target=(0.05, 0.0, 0.58),
        lens=38.0,
    )

    pattern = compat.configure_cycles_sampling(scene, 20260404, samples, False, 0, 0)
    scene.cycles.max_bounces = 4
    scene.cycles.diffuse_bounces = 2
    scene.cycles.glossy_bounces = 2
    compat.set_image_format(scene.render.image_settings, "PNG", 8)

    # Save main.blend on disk BEFORE painting the dirty unsaved image in live memory
    bpy.ops.wm.save_as_mainfile(filepath=str(main_blend), compress=False)

    # Create in-memory dirty unsaved float texture (never saved to disk, never packed!)
    d_size = 64
    yy, xx = np.indices((d_size, d_size))
    checker = ((xx // 8 + yy // 8) % 2) == 0
    dirty_arr = np.zeros((d_size, d_size, 4), dtype=np.float32)
    dirty_arr[checker] = np.array([0.12, 0.82, 0.36, 1.0], dtype=np.float32)
    dirty_arr[~checker] = np.array([0.92, 0.72, 0.14, 1.0], dtype=np.float32)

    dirty_img = bpy.data.images.new(
        "UnsavedPaint", width=d_size, height=d_size, alpha=True, float_buffer=True
    )
    dirty_img.colorspace_settings.name = "linear"
    dirty_img.alpha_mode = "STRAIGHT"
    dirty_img.pixels.foreach_set(dirty_arr.reshape(-1))
    dirty_img.use_fake_user = True
    dirty_tex_node.image = dirty_img

    if not dirty_img.is_dirty:
        raise RuntimeError("Expected UnsavedPaint to be dirty in memory before tracing")

    # Render pre-relocation ground-truth frame using exact same Cycles settings as render_frame.py
    backend = compat.configure_cycles_device(scene, device)
    compat.configure_cycles_sampling(scene, 20260404, samples, False, 0, 0)
    scene.cycles.use_denoising = False
    compat.set_image_format(scene.render.image_settings, "PNG", 8)
    pre_png = out_dir / "pre_relocation.png"
    with common.atomic_path(pre_png) as tmp_png:
        common.render(scene, tmp_png)

    # Trace live scene via RayFlock's real asset_tracer (spawns blender/asset_tracer/tracer.py!)
    trace_report = tracer.trace_current_blend(
        stage_dir,
        ocio_config=ocio_cfg,
        in_process=False,
    )
    if not trace_report.get("ok"):
        raise RuntimeError(f"asset_tracer failed: {trace_report}")

    pf = trace_report["preflight"]
    if pf.get("missing_files"):
        raise RuntimeError(f"asset_tracer reported missing files: {pf['missing_files']}")
    if "UnsavedPaint" not in pf.get("dirty_images_extracted", []):
        raise RuntimeError(f"dirty image UnsavedPaint was not extracted: {pf}")

    trace_report_path = out_dir / "trace_report.json"
    trace_report_path.write_text(json.dumps(trace_report, indent=2), encoding="utf-8")

    return {
        "ok": True,
        "scene": "scene_asset_closure",
        "src_dir": str(src_dir),
        "stage_dir": str(stage_dir),
        "manifest_path": trace_report["manifest_path"],
        "blobs_dir": trace_report["blobs_dir"],
        "manifest_hash": trace_report["manifest_hash"],
        "pre_relocation_png": str(pre_png),
        "trace_report_path": str(trace_report_path),
        "device_backend": backend,
        "seed": 20260404,
        "total_samples": samples,
        "sampling_pattern": pattern,
        "ocio_config_vpath": trace_report["manifest"].get("ocio_config_path"),
        "dirty_images_extracted": pf.get("dirty_images_extracted", []),
        "manifest_entry_count": len(trace_report["manifest"]["entries"]),
        "categories": sorted({e["category"] for e in trace_report["manifest"]["entries"]}),
    }


def materialize_and_verify_relocated(
    manifest_path: Path,
    blobs_dir: Path,
    sandbox_dir: Path,
    deleted_src_dir: Path,
) -> dict[str, Any]:
    """Materialize relocated sandbox strictly from CAS blobs and verify blend closure integrity."""
    deleted_src = Path(deleted_src_dir).resolve()
    if deleted_src.exists():
        raise RuntimeError(f"Source directory MUST be deleted before relocation check: {deleted_src}")

    main_blend, ocio_abs = tracer.materialize_sandbox_from_blobs(
        manifest_path, blobs_dir, sandbox_dir
    )
    if not main_blend.is_file():
        raise RuntimeError(f"Materialized main.blend missing: {main_blend}")
    if ocio_abs is None or not ocio_abs.is_file():
        raise RuntimeError(f"Materialized custom OCIO config missing: {ocio_abs}")

    # Open relocated main.blend in headless Blender to verify 0 missing libs, UDIM tiles, & Library Override
    res = bpy.ops.wm.open_mainfile(filepath=str(main_blend), load_ui=False, use_scripts=False)
    if "FINISHED" not in res:
        raise RuntimeError(f"Failed to open relocated {main_blend}")

    missing_libs: list[dict[str, str]] = []
    for lib in bpy.data.libraries:
        abs_p = Path(bpy.path.abspath(lib.filepath, library=lib.library)).resolve()
        if not abs_p.is_file():
            missing_libs.append({"name": lib.name, "filepath": lib.filepath, "resolved": str(abs_p)})

    udim_tiles: dict[str, bool] = {}
    for img in bpy.data.images:
        if img.source == "TILED":
            abs_pat = bpy.path.abspath(img.filepath, library=img.library)
            for tile in img.tiles:
                tpath = Path(abs_pat.replace("<UDIM>", str(tile.number))).resolve()
                udim_tiles[str(tile.number)] = tpath.is_file()

    hero = bpy.data.objects.get("HeroAsset")
    override_intact = bool(
        hero is not None
        and hero.override_library is not None
        and abs(hero.location.x - (-0.85)) < 1e-4
        and abs(hero.rotation_euler.z - 0.18) < 1e-4
    )

    dirty_img_resolved = False
    dirty_img = bpy.data.images.get("UnsavedPaint")
    if dirty_img is not None and dirty_img.filepath:
        dirty_abs = Path(bpy.path.abspath(dirty_img.filepath)).resolve()
        dirty_img_resolved = dirty_abs.is_file()

    return {
        "ok": True,
        "main_blend": str(main_blend),
        "ocio_config_path": str(ocio_abs),
        "source_deleted": not deleted_src.exists(),
        "missing_libraries": missing_libs,
        "library_count": len(bpy.data.libraries),
        "udim_tiles": udim_tiles,
        "library_override_intact": override_intact,
        "dirty_image_resolved": dirty_img_resolved,
        "closure_valid": (
            len(missing_libs) == 0
            and override_intact
            and dirty_img_resolved
            and udim_tiles.get("1001", False)
            and udim_tiles.get("1002", False)
        ),
    }


def _parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="RayFlock Golden Scene Builders")
    sub = parser.add_subparsers(dest="command", required=True)

    p1 = sub.add_parser("build-gate4a")
    p1.add_argument("--out-dir", required=True)

    p2 = sub.add_parser("build-gate4b")
    p2.add_argument("--out-dir", required=True)

    p3 = sub.add_parser("build-eevee")
    p3.add_argument("--out-dir", required=True)

    p4_ocio = sub.add_parser("write-ocio")
    p4_ocio.add_argument("--ocio-dir", required=True)

    p4 = sub.add_parser("build-closure-and-trace")
    p4.add_argument("--out-dir", required=True)
    p4.add_argument("--device", default="METAL")
    p4.add_argument("--samples", type=int, default=32)

    p4_mat = sub.add_parser("materialize-and-verify")
    p4_mat.add_argument("--manifest", required=True)
    p4_mat.add_argument("--blobs-dir", required=True)
    p4_mat.add_argument("--sandbox-dir", required=True)
    p4_mat.add_argument("--deleted-src-dir", required=True)

    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    if argv is None:
        raw = sys.argv
        argv = raw[raw.index("--") + 1 :] if "--" in raw else []
    args = _parse_args(argv)
    try:
        if args.command == "build-gate4a":
            result = build_scene_gate4a_alpha(Path(args.out_dir))
        elif args.command == "build-gate4b":
            result = build_scene_gate4b_comp(Path(args.out_dir))
        elif args.command == "build-eevee":
            result = build_scene_eevee_metal(Path(args.out_dir))
        elif args.command == "write-ocio":
            cfg = write_custom_ocio_config(Path(args.ocio_dir))
            result = {"ok": True, "ocio_config_path": str(cfg)}
        elif args.command == "build-closure-and-trace":
            result = build_closure_and_trace(
                Path(args.out_dir), device=args.device, samples=args.samples
            )
        elif args.command == "materialize-and-verify":
            result = materialize_and_verify_relocated(
                Path(args.manifest),
                Path(args.blobs_dir),
                Path(args.sandbox_dir),
                Path(args.deleted_src_dir),
            )
        else:
            raise ValueError(f"unsupported command: {args.command}")
    except Exception as exc:
        import traceback

        traceback.print_exc()
        print(SCENE_JSON_MARKER + json.dumps({"ok": False, "error": str(exc)}), flush=True)
        return 1

    print(SCENE_JSON_MARKER + json.dumps(result), flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
