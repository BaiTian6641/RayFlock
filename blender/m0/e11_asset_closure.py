# SPDX-License-Identifier: GPL-3.0-or-later
# RayFlock M0 Verification: E11 Asset Closure (save_as_mainfile copy=True + UDIM + Nested Linked .blend DAG Rewrite)
import hashlib
import json
import os
import shutil
import sys

import bpy
import numpy as np


def parse_args():
    argv = sys.argv
    if "--" in argv:
        argv = argv[argv.index("--") + 1 :]
    else:
        argv = []
    out_dir = argv[0] if len(argv) > 0 else "/tmp/rayflock_m0_e11"
    return out_dir


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def write_png_via_blender(filepath, color_rgba):
    img = bpy.data.images.new("TmpTex", width=32, height=32, alpha=True)
    pix = np.tile(np.array(color_rgba, dtype=np.float32), 32 * 32)
    img.pixels.foreach_set(pix)
    img.filepath_raw = filepath
    img.file_format = "PNG"
    img.save()
    bpy.data.images.remove(img)


def main():
    out_dir = parse_args()
    if os.path.exists(out_dir):
        shutil.rmtree(out_dir)
    src_dir = os.path.join(out_dir, "src_project")
    tex_dir = os.path.join(src_dir, "textures")
    lib_dir = os.path.join(src_dir, "libs")
    cas_dir = os.path.join(out_dir, "cas_sandbox")
    os.makedirs(tex_dir, exist_ok=True)
    os.makedirs(lib_dir, exist_ok=True)
    os.makedirs(os.path.join(cas_dir, "cas"), exist_ok=True)

    # 1. Create UDIM tiles (1001, 1002)
    bpy.ops.wm.read_factory_settings(use_empty=True)
    udim_1001 = os.path.join(tex_dir, "albedo.1001.png")
    udim_1002 = os.path.join(tex_dir, "albedo.1002.png")
    write_png_via_blender(udim_1001, (0.9, 0.2, 0.1, 1.0))
    write_png_via_blender(udim_1002, (0.1, 0.3, 0.9, 1.0))

    # 2. Build leaf library: lib_mat.blend referencing UDIM texture
    bpy.ops.wm.read_factory_settings(use_empty=True)
    mat = bpy.data.materials.new("LibUDIMMat")
    mat.use_fake_user = True
    mat.use_nodes = True
    nt = mat.node_tree
    bsdf = nt.nodes.get("Principled BSDF")
    tex_node = nt.nodes.new("ShaderNodeTexImage")
    udim_img = bpy.data.images.load(udim_1001)
    udim_img.source = "TILED"
    udim_img.tiles.new(1002)
    tex_node.image = udim_img
    nt.links.new(tex_node.outputs["Color"], bsdf.inputs["Base Color"])
    lib_mat_path = os.path.join(lib_dir, "lib_mat.blend")
    bpy.ops.wm.save_as_mainfile(filepath=lib_mat_path, compress=False)

    # 3. Build intermediate library: lib_asset.blend linking LibUDIMMat from lib_mat.blend
    bpy.ops.wm.read_factory_settings(use_empty=True)
    with bpy.data.libraries.load(lib_mat_path, link=True) as (data_from, data_to):
        data_to.materials = ["LibUDIMMat"]
    bpy.ops.mesh.primitive_cube_add(size=1.0)
    hero_obj = bpy.context.active_object
    hero_obj.name = "HeroAsset"
    hero_obj.data.materials.append(bpy.data.materials["LibUDIMMat"])
    lib_asset_path = os.path.join(lib_dir, "lib_asset.blend")
    bpy.ops.wm.save_as_mainfile(filepath=lib_asset_path, compress=False)

    # 4. Build main.blend linking HeroAsset with Library Override + dirty unsaved image
    bpy.ops.wm.read_factory_settings(use_empty=True)
    with bpy.data.libraries.load(lib_asset_path, link=True) as (data_from, data_to):
        data_to.objects = ["HeroAsset"]
    linked_obj = bpy.data.objects["HeroAsset"]
    bpy.context.scene.collection.objects.link(linked_obj)
    override_obj = linked_obj.override_create(remap_local_usages=True)
    override_obj.location = (1.5, 0.0, 0.5)

    # Dirty unsaved image (e.g. freshly texture-painted)
    dirty_img = bpy.data.images.new("UnsavedPaint", width=16, height=16, alpha=True)
    dirty_img.pixels.foreach_set(np.tile(np.array([0.2, 0.8, 0.4, 1.0], dtype=np.float32), 16 * 16))
    dirty_is_dirty_before = bool(dirty_img.is_dirty)

    main_blend = os.path.join(src_dir, "main.blend")
    bpy.ops.wm.save_as_mainfile(filepath=main_blend, compress=False)

    # 5. Snapshot copy=True, relative_remap=False + Bottom-up DAG rewrite into cas_sandbox/cas/...
    # Copy UDIM tiles into cas_sandbox/cas/udim/<hash_prefix>/albedo.<UDIM>.png preserving UDIM numbering!
    udim_group_hash = hashlib.sha256((sha256_file(udim_1001) + sha256_file(udim_1002)).encode()).hexdigest()[:16]
    cas_udim_dir = os.path.join(cas_dir, "cas", "udim", udim_group_hash)
    os.makedirs(cas_udim_dir, exist_ok=True)
    shutil.copy2(udim_1001, os.path.join(cas_udim_dir, "albedo.1001.png"))
    shutil.copy2(udim_1002, os.path.join(cas_udim_dir, "albedo.1002.png"))

    # Rewrite leaf lib_mat.blend -> cas_sandbox/cas/libs/lib_mat.blend
    cas_libs_dir = os.path.join(cas_dir, "cas", "libs")
    os.makedirs(cas_libs_dir, exist_ok=True)
    cas_lib_mat = os.path.join(cas_libs_dir, "lib_mat.blend")
    bpy.ops.wm.open_mainfile(filepath=lib_mat_path)
    for img in bpy.data.images:
        if img.source == "TILED":
            # Relative from cas_sandbox/cas/libs/ to cas_sandbox/cas/udim/<hash>/
            img.filepath = f"//../udim/{udim_group_hash}/albedo.<UDIM>.png"
    bpy.ops.wm.save_as_mainfile(filepath=cas_lib_mat, copy=True, relative_remap=False, compress=False)

    # Rewrite mid lib_asset.blend -> cas_sandbox/cas/libs/lib_asset.blend
    cas_lib_asset = os.path.join(cas_libs_dir, "lib_asset.blend")
    bpy.ops.wm.open_mainfile(filepath=lib_asset_path)
    for lib in bpy.data.libraries:
        if os.path.basename(bpy.path.abspath(lib.filepath)) == "lib_mat.blend":
            lib.filepath = "//lib_mat.blend"
    bpy.ops.wm.save_as_mainfile(filepath=cas_lib_asset, copy=True, relative_remap=False, compress=False)

    # Rewrite main.blend -> cas_sandbox/main.blend
    cas_main = os.path.join(cas_dir, "main.blend")
    bpy.ops.wm.open_mainfile(filepath=main_blend)
    for lib in bpy.data.libraries:
        if os.path.basename(bpy.path.abspath(lib.filepath)) == "lib_asset.blend":
            lib.filepath = "//cas/libs/lib_asset.blend"
    bpy.ops.wm.save_as_mainfile(filepath=cas_main, copy=True, relative_remap=False, compress=False)

    # 6. Destroy original src_dir completely to PROVE zero hidden absolute references remain!
    shutil.rmtree(src_dir)

    # 7. Open relocated cas_sandbox/main.blend and verify integrity
    bpy.ops.wm.open_mainfile(filepath=cas_main)
    missing_libs = []
    for lib in bpy.data.libraries:
        abs_p = bpy.path.abspath(lib.filepath)
        if not os.path.exists(abs_p):
            missing_libs.append({"name": lib.name, "filepath": lib.filepath, "abs": abs_p})

    udim_verified = []
    for img in bpy.data.images:
        if img.source == "TILED":
            abs_pattern = bpy.path.abspath(img.filepath, library=img.library)
            tile_exists = {}
            for tile in img.tiles:
                tp = abs_pattern.replace("<UDIM>", str(tile.number))
                tile_exists[str(tile.number)] = os.path.exists(tp)
            udim_verified.append({"name": img.name, "filepath": img.filepath, "tiles": tile_exists})

    hero = bpy.data.objects.get("HeroAsset")
    override_intact = bool(hero is not None and hero.override_library is not None and abs(hero.location.x - 1.5) < 1e-4)

    report = {
        "experiment": "E11_asset_closure_dag_udim_override",
        "blender_version": list(bpy.app.version),
        "dirty_image_detected": dirty_is_dirty_before,
        "src_project_deleted_before_reload": not os.path.exists(src_dir),
        "missing_libraries_after_relocate": missing_libs,
        "udim_verified": udim_verified,
        "library_override_intact": override_intact,
        "pass": (
            len(missing_libs) == 0
            and override_intact
            and len(udim_verified) == 1
            and all(udim_verified[0]["tiles"].values())
        ),
    }
    with open(os.path.join(out_dir, "e11_report.json"), "w", encoding="utf-8") as f:
        json.dump(report, f, indent=2)
    print("M0_E11_JSON:" + json.dumps(report))


if __name__ == "__main__":
    main()
