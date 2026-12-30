# SPDX-License-Identifier: GPL-3.0-or-later
"""Blender-side fixtures and independent pixel checks using its bundled image libraries."""

import json
from pathlib import Path
import sys
from types import SimpleNamespace
from unittest.mock import patch

import bpy
import numpy as np
import OpenImageIO as oiio

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))


def setup(root):
    scene = bpy.context.scene
    r = scene.render
    r.engine = "CYCLES"
    r.compositor_device = "CPU"
    r.resolution_x, r.resolution_y, r.resolution_percentage = 96, 72, 100
    r.film_transparent = True
    scene.view_settings.view_transform = "AgX"
    scene.view_settings.look = "None"
    c = scene.cycles
    c.device = "CPU"
    c.samples, c.seed = 96, 4267
    c.use_adaptive_sampling = c.use_denoising = c.use_sample_subset = False
    c.sampling_pattern = "TABULATED_SOBOL"
    layer = scene.view_layers[0]
    layer.use_pass_z = layer.use_pass_normal = layer.cycles.denoising_store_passes = True
    cube = scene.objects["Cube"]
    material = bpy.data.materials.new("TestMaterial")
    material.use_nodes = True
    bsdf = material.node_tree.nodes.get("Principled BSDF")
    bsdf.inputs["Emission Color"].default_value = (1.0, 0.35, 0.04, 1.0)
    bsdf.inputs["Emission Strength"].default_value = 4
    material.node_tree.nodes.new("ShaderNodeTexImage").name = "Texture"
    scene.world.node_tree.nodes.new("ShaderNodeMapping")
    cube.data.materials.clear()
    cube.data.materials.append(material)
    bpy.ops.mesh.primitive_plane_add(size=6, location=(0, 0, -1.05))

    r.use_compositing = True
    tree = bpy.data.node_groups.new("Glow", "CompositorNodeTree")
    scene.compositing_node_group = tree
    tree.interface.new_socket(name="Image", in_out="OUTPUT", socket_type="NodeSocketColor")
    source = tree.nodes.new("CompositorNodeRLayers")
    glow = tree.nodes.new("CompositorNodeGlare")
    glow.inputs["Threshold"].default_value = 0.6
    glow.inputs["Strength"].default_value = 0.85
    output = tree.nodes.new("NodeGroupOutput")
    tree.links.new(source.outputs["Image"], glow.inputs["Image"])
    tree.links.new(glow.outputs["Image"], output.inputs["Image"])
    file = tree.nodes.new("CompositorNodeOutputFile")
    file.directory = str(root / "direct_passes") + "/"
    file.file_name = "Glow_"
    file.format.media_type = "IMAGE"
    file.format.file_format = "PNG"
    file.file_output_items.clear()
    file.file_output_items.new("RGBA", name="Result")
    tree.links.new(glow.outputs["Image"], file.inputs["Result"])

    tint = bpy.data.node_groups.new("Post", "CompositorNodeTree")
    for direction in ("INPUT", "OUTPUT"):
        tint.interface.new_socket(name="Image", in_out=direction, socket_type="NodeSocketColor")
    adjustment = tint.nodes.new("CompositorNodeBrightContrast")
    adjustment.inputs["Bright"].default_value = 0.2
    tint.links.new(tint.nodes.new("NodeGroupInput").outputs["Image"], adjustment.inputs["Image"])
    tint.links.new(adjustment.outputs["Image"], tint.nodes.new("NodeGroupOutput").inputs["Image"])
    fx = scene.compositor_effects.new("Tint")
    fx.node_group = tint
    fx.enable_for_render = True
    assert len(scene.compositor_effects) == 2
    r.image_settings.media_type = "IMAGE"
    r.image_settings.file_format = "PNG"
    r.image_settings.color_depth = "8"
    bpy.ops.wm.save_as_mainfile(filepath=str(root / "fixture.blend"))
    r.filepath = str(root / "direct.png")
    bpy.ops.render.render(write_still=True)
    r.use_compositing = False
    r.image_settings.media_type = "MULTI_LAYER_IMAGE"
    r.image_settings.file_format = "OPEN_EXR_MULTILAYER"
    r.image_settings.color_depth = "32"
    r.image_settings.exr_codec = "ZIP"
    r.filepath = str(root / "direct.exr")
    bpy.ops.render.render(write_still=True)


def parts(path):
    source = oiio.ImageInput.open(str(path))
    assert source, (path, oiio.geterror())
    result = {}
    try:
        while source.seek_subimage(len(result), 0):
            spec = source.spec()
            name = spec.get_string_attribute("name")
            assert name not in result and spec.get_string_attribute("compression") == "zip"
            assert spec.format == oiio.FLOAT
            result[name] = (spec.channelnames, source.read_image(oiio.FLOAT))
    finally:
        source.close()
    return result


def png(path):
    return oiio.ImageBuf(str(path)).get_pixels(oiio.UINT8)


def verify(root):
    a, b, merged, direct = [parts(root / file) for file in
                             ("slice_0_32.exr", "slice_32_64.exr", "merged.exr", "direct.exr")]
    names = ["ViewLayer." + name for name in (
        "Combined", "Depth", "Normal", "Denoising Albedo", "Denoising Specular Albedo",
        "Denoising Normal", "Denoising Roughness", "Denoising Depth")]
    assert list(a) == list(b) == list(merged) == list(direct) == names
    for name in names:
        channels, actual = merged[name]
        assert channels == a[name][0] == b[name][0] == direct[name][0]
        left, right = a[name][1].astype(np.float64), b[name][1].astype(np.float64)
        expected = np.minimum(left, right) if name.endswith("Depth") else left*(32/96) + right*(64/96)
        np.testing.assert_array_equal(actual, expected.astype(np.float32), err_msg=name)
    combined = merged[names[0]][1]
    assert combined.max() > 1 and np.any((combined[:, :, 3] > 0) & (combined[:, :, 3] < 1))
    delta = np.abs(combined - direct[names[0]][1])
    np.testing.assert_allclose(combined, direct[names[0]][1], rtol=2e-6, atol=1e-5)
    reference = png(root / "direct.png")
    assert np.ptp(reference[:, :, :3]) > 128
    final = png(root / "final.png")
    difference = np.abs(reference.astype(int) - final)
    print("PIXEL_METRICS:" + json.dumps({"max_exr_delta": float(delta.max()),
                                        "png_delta": int(difference.max()),
                                        "changed_channels": int(np.count_nonzero(difference))}), flush=True)
    np.testing.assert_array_equal(reference, final)
    np.testing.assert_array_equal(reference, png(root / "fallback.png"))
    actual = next((root / "file_outputs").rglob("*.png"))
    aux_ref = png(next((root / "direct_passes").glob("*.png")))
    aux_diff = np.abs(aux_ref.astype(int) - png(actual))
    assert int(aux_diff.max()) <= 1 and int(np.count_nonzero(aux_diff)) <= max(4, aux_ref.size // 2000), (
        f"aux file_output drift: max={int(aux_diff.max())} changed={int(np.count_nonzero(aux_diff))}/{aux_ref.size}"
    )


def synthetic(root):
    from finalizer.merge_exr_oiio import merge, sample_counts

    for start in (4, 6):
        try:
            sample_counts([dict(sample_start=0, sample_count=5), dict(sample_start=start, sample_count=2)])
        except ValueError:
            pass
        else:
            raise AssertionError("accepted a gap or overlap")

    # A nearer, lighter contributor must win the entire vector and ID, even
    # when the other contributor wins Denoising Depth.
    for multipart, depth in ((False, True), (True, True), (False, False)):
        values = {"Normal.Z": [[-1, 1], [1, -1]], "Denoising Normal.Z": [[1, 0], [0, 1]],
                  "Denoising Depth.Z": [[5, 2], [3, 6]], "Combined.A": [[0, 1], [1, 0]],
                  "Mist.Z": [[0, 1], [1, 0]], "Vector.X": [[1, 2], [3, 4]],
                  "Vector.Y": [[5, 6], [7, 8]], "IndexMA.X": [[10, 11], [20, 21]],
                  "Object Index.X": [[31, 32], [41, 42]], "IndexOB.X": [[1, 2], [3, 4]]}
        if depth:
            values["Depth.Z"] = [[1, 9], [4, 2]]
        groups = {}
        for ch in values:
            key = "Layer." + ch.rsplit(".", 1)[0] if multipart else ""
            groups.setdefault(key, []).append(ch)
        slices = []
        for k in range(2):
            path = str(root / f"synthetic{k}.exr")
            out = oiio.ImageOutput.create(path)
            specs = []
            for name, channels in groups.items():
                spec = oiio.ImageSpec(2, 1, len(channels), oiio.FLOAT)
                spec.channelnames = tuple("Layer." + ch for ch in channels)
                if name:
                    spec.attribute("name", name)
                specs.append(spec)
            assert out.open(path, tuple(specs) if multipart else specs[0])
            for i, channels in enumerate(groups.values()):
                if i:
                    assert out.open(path, specs[i], "AppendSubimage")
                pixels = np.array([values[ch][k] for ch in channels], dtype=np.float32).T
                assert out.write_image(np.ascontiguousarray(pixels[None]))
            assert out.close()
            slices.append({"exr_path": path, "sample_count": 1 if k == 0 else 3})
        destination = root / "synthetic.exr"
        merge(slices, destination)
        for channels, data in parts(destination).values():
            for ci, channel in enumerate(channels):
                name = channel.removeprefix("Layer.")
                left, right = np.array(values[name])
                if name.startswith(("Vector", "Index", "Object Index")):
                    expected = [left[0], right[1]] if depth else right
                elif name.endswith("Depth.Z"):
                    expected = np.minimum(left, right)
                else:
                    expected = left*0.25 + right*0.75
                np.testing.assert_array_equal(data[0, :, ci], expected, err_msg=name)


def adapters(root):
    from adapters import compat
    from live_session import patches, frames
    import zstandard

    raw = bytes(range(256)) * 1024
    with patch.dict(sys.modules, zstandard=None):
        assert zstandard.ZstdDecompressor().decompress(frames.zstd(raw)) == raw

    calls = []
    gpu = SimpleNamespace(init=lambda: calls.append("init"),
                          platform=SimpleNamespace(renderer_get=lambda: calls.append("renderer") or "llvmpipe"))
    with patch.dict(sys.modules, gpu=gpu), patch.object(compat, "metal_unavailable", return_value=False):
        try:
            compat.check_gpu_hardware_guard()
        except SystemExit as error:
            assert error.code == 78
        else:
            raise AssertionError("software renderer accepted")
    assert calls == ["init", "renderer"]
    for token in ("Lavapipe", "SWRast", "SwiftShader", "Mesa Software"):
        assert compat.is_software_renderer(token)
    assert not compat.is_software_renderer("Apple M1")
    for version in ((4, 2, 4), (5, 3, 0)):
        assert compat.blackwell_block(version, "NVIDIA RTX PRO 4000 Blackwell SFF")
    assert not compat.blackwell_block((5, 3, 1), "Blackwell")
    assert compat.blackwell_block((5, 3, 1), "Blackwell", "575.1")
    cuda = SimpleNamespace(id="CUDA_Blackwell_0000:01:00", type="CUDA", name="Blackwell")
    smi = SimpleNamespace(stdout="00000000:01:00.0, GPU-one, 620.1, 1, 24467, 22467")
    with patch.object(compat.subprocess, "run", return_value=smi):
        device = compat.nvidia_devices([cuda])[cuda.id]
        assert device["uuid"] == "GPU-one" and "ECC" in compat.device_block(cuda, device)
    intel_pci = SimpleNamespace(id="ONEAPI_Intel_Arc_Pro_B50_0000:05:00", type="ONEAPI", name="Intel Arc Pro B50")
    ok_pci, ids_pci = compat.match_requested_device(intel_pci, {}, {"INTEL-DRM-0000:05:00.0"}, 2)
    assert ok_pci and "INTEL-DRM-0000:05:00.0" in ids_pci
    intel_idx = SimpleNamespace(id="ONEAPI_Intel_Arc_Pro_B50_0", type="ONEAPI", name="Intel Arc Pro B50")
    ok_idx, ids_idx = compat.match_requested_device(intel_idx, {}, {"INTEL-DRM-0000:05:00.0"}, 1)
    assert ok_idx and "INTEL-DRM-0000:05:00.0" in ids_idx
    ok_multi, _ = compat.match_requested_device(intel_idx, {}, {"INTEL-DRM-0000:05:00.0"}, 2)
    assert not ok_multi
    legacy = SimpleNamespace(inputs={}, use_hdr=False, prefilter="FAST", quality="FAST")
    compat.configure_denoise_node(legacy)
    assert legacy.use_hdr and legacy.prefilter == "ACCURATE" and legacy.quality == "HIGH"
    file = SimpleNamespace(type="OUTPUT_FILE", base_path="", file_slots=[SimpleNamespace(path="../bad/")])
    old_scene = SimpleNamespace(node_tree=SimpleNamespace(nodes=[file]))
    dirs = compat.redirect_file_output_nodes(old_scene, root)
    assert file.base_path == dirs[0] and Path(file.base_path).parent == root
    assert "/" not in file.file_slots[0].path
    for version, family in (((4, 2, 0), "v42"), ((4, 5, 0), "v44"), ((5, 2, 0), "v50"), ((5, 3, 1), "v53")):
        fake = SimpleNamespace(app=SimpleNamespace(version=version))
        with patch.object(compat, "bpy", fake):
            assert compat.version_family() == family
            assert compat.get_eevee_engine_id(old_scene).endswith("_NEXT") == (version[0] == 4)

    scene = bpy.context.scene
    scene.render.engine = "CYCLES"
    scene.world.node_tree.nodes.new("ShaderNodeMapping")
    material = bpy.data.materials.new("Surface")
    material.use_nodes = True
    texture = material.node_tree.nodes.new("ShaderNodeTexImage")
    texture.name = "Texture"
    cas = root / "cas"
    cas.mkdir()
    png_path = cas / "tex.png"
    image = oiio.ImageOutput.create(str(png_path))
    assert image.open(str(png_path), oiio.ImageSpec(2, 2, 3, oiio.UINT8))
    assert image.write_image(np.zeros((2, 2, 3), dtype=np.uint8))
    assert image.close()
    matrix = [1, 0, 0, 2, 0, 1, 0, 3, 0, 0, 1, 4, 0, 0, 0, 1]
    shader = dict(material_name="Surface", node_name="Principled BSDF")
    diff = dict(camera=dict(follow_view3d=True, is_ortho=True, ortho_scale=5, shift_y=0.25,
                            matrix_world=matrix, lens_mm=53),
                lights=[dict(name="Light", energy=550, size=0.5, color=[1, 0.5, 0])],
                objects=[dict(name="Cube", matrix_world=matrix, hide_render=True)],
                shader_inputs=[dict(**shader, input_name="Roughness", value=0.25),
                               dict(**shader, input_name="Normal", value=[1, 0, 0]),
                               dict(**shader, input_name="Base Color", value=[0, 1, 0, 1]),
                               dict(material_name="Surface", node_name="Texture", input_name="Image",
                                    value="//cas/tex.png")],
                world=dict(strength=0.25, color=[1, 0, 0], rotation_rad=0.5), frame=2,
                samples=3, denoise=True, resolution_x=100, resolution_y=80)
    patches.apply_diff(scene, diff, cas)
    camera = scene.camera.data
    assert (camera.sensor_width, camera.type, camera.ortho_scale, camera.shift_y) == (72, "ORTHO", 5, 0.25)
    assert scene.objects["Cube"].hide_render and tuple(scene.objects["Cube"].location) == (2, 3, 4)
    assert scene.objects["Light"].data.energy == 550 and scene.frame_current == 2
    assert scene.world.node_tree.nodes["Mapping"].inputs["Rotation"].default_value.z == 0.5
    assert scene.cycles.samples == 3 and scene.cycles.use_denoising and scene.render.resolution_x == 100
    assert material.node_tree.nodes["Principled BSDF"].inputs["Roughness"].default_value == 0.25
    assert Path(texture.image.filepath) == png_path
    for value in ("../tex.png", "/tmp/tex.png", "//cas/../../bad", "C:\\bad"):
        try:
            patches.cas_texture(cas, value)
        except ValueError:
            pass
        else:
            raise AssertionError("unsafe texture path")


if __name__ == "__main__":
    mode, directory = sys.argv[sys.argv.index("--") + 1:]
    {"setup": setup, "verify": verify, "synthetic": synthetic, "adapters": adapters}[mode](Path(directory))
    print("CHECK_OK")
