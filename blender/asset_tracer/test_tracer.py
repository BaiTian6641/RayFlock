# SPDX-License-Identifier: GPL-3.0-or-later
"""End-to-end & unit test suite for RayFlock 9-Category Pre-Open CAS Asset Closure.

Runnable BOTH ways:
  1. Host Python (runs pure-Python unit tests + invokes Blender 5.3.1 for full E2E):
       python3 -B blender/asset_tracer/test_tracer.py -v
  2. Directly inside Blender 5.3.1:
       /Applications/Blender.app/Contents/MacOS/Blender --background --factory-startup \
         --disable-autoexec --python-exit-code 1 --python blender/asset_tracer/test_tracer.py
"""

from __future__ import annotations

import glob
import hashlib
import json
import os
from pathlib import Path
import shutil
import struct
import subprocess
import sys
import tempfile
import unittest
import wave

_THIS_DIR = Path(__file__).resolve().parent
_BLENDER_DIR = _THIS_DIR.parent
if str(_BLENDER_DIR) not in sys.path:
    sys.path.insert(0, str(_BLENDER_DIR))

from asset_tracer.ocio_tracer import parse_ocio_config, trace_ocio_config
from asset_tracer.path_utils import (
    CaseCollisionError,
    CaseSafePathAllocator,
    InvalidVirtualPathError,
    ManifestValidationError,
    blender_relative_path,
    build_cas_vpath,
    canonical_manifest_bytes,
    check_case_collisions,
    is_valid_sha256_hex,
    sanitize_filename,
    sanitize_virtual_path,
    sha256_bytes,
    sha256_file_and_size,
    validate_manifest,
)
from asset_tracer.usd_tracer import trace_alembic_dependencies, trace_usd_dependencies

try:
    import bpy  # type: ignore[import-not-found]

    IN_BLENDER = True
except ImportError:
    bpy = None
    IN_BLENDER = False

BLENDER_EXE = os.environ.get("BLENDER_EXE", "/Applications/Blender.app/Contents/MacOS/Blender")


# ---------------------------------------------------------------------------
# Pure-Python Unit Tests (Run on both Host Python and Blender Python)
# ---------------------------------------------------------------------------

class TestPathUtilsAndWave0Parity(unittest.TestCase):
    """Exact parity checks against Go's internal/protocol/validate.go & protocol_test.go."""

    def test_canonical_manifest_bytes(self):
        entry = dict(category="blend", size_bytes=7, sha256="a" * 64, virtual_path="main.blend")
        manifest = dict(entries=[entry], preflight_notes=["光<&>\u2028\u2029"], blender_version="5.3.1",
                        main_blend_path="main.blend", schema_version=1)
        expected = ('{"schema_version":1,"main_blend_path":"main.blend","blender_version":"5.3.1",'
                    '"entries":[{"virtual_path":"main.blend","sha256":"' + "a" * 64 +
                    '","size_bytes":7,"category":"blend"}],'
                    '"preflight_notes":["光\\u003c\\u0026\\u003e\\u2028\\u2029"]}')
        self.assertEqual(canonical_manifest_bytes(manifest), expected.encode("utf-8"))

    def test_sanitize_virtual_path_valid_vectors(self):
        valid = [
            "main.blend",
            "cas/textures/albedo.1001.png",
            "cas/libs/hero_asset.blend",
            "ocio/config.ocio",
        ]
        for raw in valid:
            self.assertEqual(sanitize_virtual_path(raw), raw)

    def test_sanitize_virtual_path_invalid_vectors(self):
        invalid = [
            "",
            "/etc/passwd",
            "../secret.blend",
            "a/../../b",
            r"cas\tex.png",
            "C:/Windows/win.ini",
            "cas/./main.blend",
            "cas//double.blend",
            "cas/CON.png",
            "cas/aux/a.png",
            "cas/bad\x00name.png",
            "cas/trailing ",
            "cas/trailing.",
            "~/home.blend",
            "cas/sub:colon.png",
            "a" * 1025,
            "cas/LPT9.txt",
            "cas/COM1",
            "cas/NUL.exr",
        ]
        for raw in invalid:
            with self.subTest(raw=raw):
                with self.assertRaises(InvalidVirtualPathError):
                    sanitize_virtual_path(raw)

    def test_validate_manifest_and_case_collision_rejection(self):
        sha_a = "a" * 64
        sha_b = "b" * 64
        good = {
            "schema_version": 1,
            "main_blend_path": "scene/main.blend",
            "blender_version": "5.3.1",
            "entries": [
                {"virtual_path": "scene/main.blend", "sha256": sha_a, "size_bytes": 1024, "category": "blend"},
                {"virtual_path": "cas/tex/Albedo.png", "sha256": sha_b, "size_bytes": 512, "category": "image"},
            ],
        }
        validate_manifest(good)

        # Case-insensitive collision MUST be rejected!
        collision = json.loads(json.dumps(good))
        collision["entries"].append(
            {"virtual_path": "cas/tex/albedo.png", "sha256": sha_b, "size_bytes": 512, "category": "image"}
        )
        with self.assertRaises(CaseCollisionError):
            validate_manifest(collision)
        with self.assertRaises(CaseCollisionError):
            check_case_collisions(["cas/tex/Albedo.png", "cas/tex/albedo.png"])

        # Reserved .rayflock_tx path MUST be rejected!
        tx_bad = json.loads(json.dumps(good))
        tx_bad["entries"].append(
            {"virtual_path": ".rayflock_tx/cache.tx", "sha256": sha_b, "size_bytes": 16, "category": "cache"}
        )
        with self.assertRaises(ManifestValidationError):
            validate_manifest(tx_bad)

        # Uppercase hex SHA256 MUST be rejected (Go requires lowercase hex)
        self.assertFalse(is_valid_sha256_hex("A" * 64))
        self.assertTrue(is_valid_sha256_hex(sha_a))

    def test_blender_relative_path_posix(self):
        self.assertEqual(
            blender_relative_path("cas/images/abc_tex.png", "main.blend"),
            "//cas/images/abc_tex.png",
        )
        self.assertEqual(
            blender_relative_path("cas/udim/1234/albedo.<UDIM>.png", "cas/libs/deadbeef_mat.blend"),
            "//../udim/1234/albedo.<UDIM>.png",
        )
        self.assertEqual(
            blender_relative_path("cas/libs/1111_mat.blend", "cas/libs/2222_asset.blend"),
            "//1111_mat.blend",
        )
        self.assertEqual(
            blender_relative_path("cas/sequences/abcd", "main.blend", trailing_slash=True),
            "//cas/sequences/abcd/",
        )

    def test_sanitize_filename_and_allocator(self):
        self.assertEqual(sanitize_filename("CON.png"), "_CON.png")
        self.assertEqual(sanitize_filename("albedo.<UDIM>.png", preserve_udim_tag=True), "albedo.<UDIM>.png")
        alloc = CaseSafePathAllocator()
        p1 = alloc.allocate_unique("cas/images/Tex.png", "1" * 64)
        p2 = alloc.allocate_unique("cas/images/tex.png", "2" * 64)
        self.assertNotEqual(p1.lower(), p2.lower())
        # Same path + same hash deduplicates cleanly
        self.assertEqual(alloc.allocate_unique("cas/images/Tex.png", "1" * 64), p1)


class TestOCIOAndUSDUnit(unittest.TestCase):
    def test_ocio_parser_and_closure_with_external_lut(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            ocio_dir = root / "ocio_cfg"
            luts_dir = ocio_dir / "luts"
            ext_dir = root / "external_luts"
            luts_dir.mkdir(parents=True)
            ext_dir.mkdir(parents=True)

            (luts_dir / "srgb_to_lin.spi1d").write_text(
                "Version 1\nFrom 0.0 1.0\nLength 2\nComponents 1\n{\n 0.0\n 1.0\n}\n",
                encoding="utf-8",
            )
            (ext_dir / "grade.cube").write_text(
                "LUT_1D_SIZE 2\n0.0 0.0 0.0\n1.0 1.0 1.0\n",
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
                    "displays:",
                    "  sRGB:",
                    "    - !<View> {name: Standard, colorspace: sRGB_view}",
                    "colorspaces:",
                    "  - !<ColorSpace>",
                    "    name: linear",
                    "    family: linear",
                    "  - !<ColorSpace>",
                    "    name: sRGB_view",
                    "    from_scene_reference: !<GroupTransform>",
                    "      children:",
                    "        - !<ColorSpaceTransform> {src: Linear Rec.709, dst: sRGB}",
                    "        - !<FileTransform> {src: srgb_to_lin.spi1d, direction: inverse}",
                    "        - !<FileTransform> {src: ../external_luts/grade.cube}",
                    "",
                ]),
                encoding="utf-8",
            )

            sp, _env, refs = parse_ocio_config(cfg_path.read_text(encoding="utf-8"))
            self.assertEqual(sp, ["luts"])
            self.assertIn("srgb_to_lin.spi1d", refs)
            self.assertIn("../external_luts/grade.cube", refs)

            res = trace_ocio_config(root / "staging", explicit_config_path=cfg_path)
            self.assertEqual(res.ocio_config_vpath, "cas/ocio/config.ocio")
            self.assertEqual(res.missing_files, [])
            vpaths = {f.virtual_path for f in res.files}
            self.assertIn("cas/ocio/config.ocio", vpaths)
            self.assertIn("cas/ocio/luts/srgb_to_lin.spi1d", vpaths)
            self.assertTrue(any(vp.startswith("cas/ocio/_external/") and vp.endswith("grade.cube") for vp in vpaths))

    def test_usd_fallback_and_alembic_sequence(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            usd_dir = root / "usd"
            sub_dir = usd_dir / "sub"
            tex_dir = usd_dir / "tex"
            sub_dir.mkdir(parents=True)
            tex_dir.mkdir(parents=True)
            (tex_dir / "wood.1001.png").write_bytes(b"PNG1001")
            (tex_dir / "wood.1002.png").write_bytes(b"PNG1002")
            (sub_dir / "mat.usda").write_text(
                '#usda 1.0\ndef Material "Wood" {\n    asset inputs:file = @../tex/wood.<UDIM>.png@\n}\n',
                encoding="utf-8",
            )
            root_usd = usd_dir / "prop.usda"
            root_usd.write_text(
                '#usda 1.0\n(\n    subLayers = [@./sub/mat.usda@]\n)\ndef Xform "Prop" {}\n',
                encoding="utf-8",
            )

            fb = trace_usd_dependencies(root_usd, force_fallback=True)
            self.assertFalse(fb.used_pxr)
            self.assertEqual(fb.missing_files, [])
            names = {Path(f.virtual_path).name for f in fb.files}
            self.assertEqual(names, {"prop.usda", "mat.usda", "wood.1001.png", "wood.1002.png"})

            abc_dir = root / "abc"
            abc_dir.mkdir()
            for i in (1, 2, 3):
                (abc_dir / f"cloth_{i:04d}.abc").write_bytes(f"ABC{i}".encode())
            abc_res = trace_alembic_dependencies(abc_dir / "cloth_0001.abc", is_sequence=True)
            self.assertTrue(abc_res.is_sequence)
            self.assertEqual(len(abc_res.files), 3)


# ---------------------------------------------------------------------------
# Blender 5.3.1 End-to-End Integration Helpers & Tests
# ---------------------------------------------------------------------------

def _write_png(filepath: Path, color_rgba: tuple[float, float, float, float], size: int = 16, noise: bool = False) -> None:
    import numpy as np

    img = bpy.data.images.new("__tmp_png__", width=size, height=size, alpha=True)
    if noise:
        rng = np.random.default_rng(42)
        arr = rng.random(size * size * 4, dtype=np.float32)
        arr[3::4] = 1.0
    else:
        arr = np.tile(np.array(color_rgba, dtype=np.float32), size * size)
    img.pixels.foreach_set(arr)
    img.filepath_raw = str(filepath)
    img.file_format = "PNG"
    img.save()
    bpy.data.images.remove(img)


def _write_wav(filepath: Path, samples: int = 800) -> None:
    with wave.open(str(filepath), "wb") as wf:
        wf.setnchannels(1)
        wf.setsampwidth(2)
        wf.setframerate(8000)
        wf.writeframes(struct.pack(f"<{samples}h", *([0] * samples)))


def _find_sample_font_file() -> Path:
    patterns = [
        "/Applications/Blender.app/Contents/Resources/*/datafiles/fonts/*.woff2",
        "/Applications/Blender.app/Contents/Resources/*/datafiles/fonts/*.ttf",
        "/System/Library/Fonts/Supplemental/*.ttf",
        "/usr/share/fonts/truetype/*/*.ttf",
    ]
    for pat in patterns:
        matches = sorted(glob.glob(pat))
        if matches:
            return Path(matches[0])
    raise RuntimeError("No sample font file found on host for font tracing test")


def _write_valid_ocio_config(ocio_dir: Path) -> Path:
    luts_dir = ocio_dir / "luts"
    luts_dir.mkdir(parents=True, exist_ok=True)
    lut_file = luts_dir / "linear_gain.spi1d"
    lut_file.write_text(
        "Version 1\nFrom 0.0 1.0\nLength 2\nComponents 1\n{\n 0.0\n 1.0\n}\n",
        encoding="utf-8",
    )
    cfg = ocio_dir / "config.ocio"
    cfg.write_text(
        "\n".join([
            "ocio_profile_version: 2",
            "search_path: luts",
            "roles:",
            "  default: linear",
            "  scene_linear: linear",
            "  data: raw",
            "displays:",
            "  sRGB:",
            "    - !<View> {name: Standard, colorspace: sRGB}",
            "active_displays: [sRGB]",
            "active_views: [Standard]",
            "colorspaces:",
            "  - !<ColorSpace>",
            "    name: linear",
            "    family: linear",
            "  - !<ColorSpace>",
            "    name: raw",
            "    isdata: true",
            "  - !<ColorSpace>",
            "    name: sRGB",
            "    from_scene_reference: !<FileTransform> {src: linear_gain.spi1d}",
            "",
        ]),
        encoding="utf-8",
    )
    return cfg


def _ensure_mat_node_tree(mat):
    if getattr(mat, "node_tree", None) is None and hasattr(mat, "use_nodes"):
        mat.use_nodes = True
    return mat.node_tree


def _check_dirty_packed_image(root: Path) -> None:
    from asset_tracer import tracer

    bpy.ops.wm.read_factory_settings(use_empty=True)
    original = root / "red.png"
    _write_png(original, (1, 0, 0, 1))
    image = bpy.data.images.load(str(original))
    image.use_fake_user = True
    image.pack()
    packed = bytes(image.packed_file.data)
    image.pixels[:] = [0, 1, 0, 1] * (16 * 16)
    assert image.is_dirty and bytes(image.packed_file.data) == packed

    report = tracer.trace_current_blend(
        root / "stage", smart_unpack=True, smart_unpack_min_bytes=1, in_process=False
    )
    assert image.is_dirty and bytes(image.packed_file.data) == packed
    assert report["preflight"]["dirty_images_extracted"] == [image.name]
    assert not report["preflight"]["unpacked_assets"]
    entry, = (e for e in report["manifest"]["entries"] if e["category"] == "image")
    sha = entry["sha256"]
    blob = Path(report["blobs_dir"]) / sha[:2] / sha
    assert sha == sha256_bytes(blob.read_bytes()) != sha256_bytes(packed)

    # Check the actual relocated texture through the rewritten datablock as well.
    sandbox = root / "sandbox"
    main, _ = tracer.materialize_sandbox_from_blobs(report["manifest_path"], report["blobs_dir"], sandbox)
    bpy.ops.wm.open_mainfile(filepath=str(main), load_ui=False, use_scripts=False)
    traced = bpy.data.images["red.png"]
    assert traced.packed_file is None and traced.filepath == "//" + entry["virtual_path"]
    assert list(traced.pixels[:]) == [0, 1, 0, 1] * (16 * 16)


def _run_blender_e2e_suite() -> None:
    import numpy as np
    import PyOpenColorIO as ocio  # type: ignore[import-not-found]
    from asset_tracer import tracer

    with tempfile.TemporaryDirectory(prefix="rf_stream_k_e2e_") as tmp_root:
        root = Path(tmp_root).resolve()
        _check_dirty_packed_image(root)
        src_dir = root / "src_project"
        tex_dir = src_dir / "textures"
        seq_dir = src_dir / "seq"
        vse_dir = src_dir / "vse"
        vdb_dir = src_dir / "vdb"
        usd_dir = src_dir / "usd"
        abc_dir = src_dir / "alembic"
        cache_dir = src_dir / "caches"
        gn_bake_dir = src_dir / "gn_bake"
        fluid_dir = src_dir / "fluid_cache"
        lib_dir = src_dir / "libs"
        ocio_dir = src_dir / "ocio"
        font_dir = src_dir / "fonts"
        ies_dir = src_dir / "ies"
        osl_dir = src_dir / "osl"
        audio_dir = src_dir / "audio"

        for d in (
            tex_dir, seq_dir, vse_dir, vdb_dir, usd_dir / "sub",
            abc_dir, cache_dir, gn_bake_dir, fluid_dir / "data",
            lib_dir, ocio_dir, font_dir, ies_dir, osl_dir, audio_dir,
        ):
            d.mkdir(parents=True, exist_ok=True)

        # Fake derived blender_tx/*.tx sibling cache (MUST be skipped from CAS!)
        tx_sibling = tex_dir / "blender_tx"
        tx_sibling.mkdir(parents=True, exist_ok=True)
        (tx_sibling / "albedo.1001.tx").write_bytes(b"FAKE_DERIVED_TX_CACHE")

        # 1. Create source textures (UDIM 1001 & 1002 + packed large texture + packed tiny texture + image seq + VSE)
        bpy.ops.wm.read_factory_settings(use_empty=True)
        udim_1001 = tex_dir / "albedo.1001.png"
        udim_1002 = tex_dir / "albedo.1002.png"
        _write_png(udim_1001, (0.9, 0.2, 0.1, 1.0), size=16)
        _write_png(udim_1002, (0.1, 0.3, 0.9, 1.0), size=16)

        big_packed_src = tex_dir / "packed_big_noise.png"
        _write_png(big_packed_src, (1.0, 1.0, 1.0, 1.0), size=96, noise=True)
        assert big_packed_src.stat().st_size > 4096

        tiny_packed_src = tex_dir / "packed_tiny.png"
        _write_png(tiny_packed_src, (0.5, 0.5, 0.5, 1.0), size=4, noise=False)
        assert tiny_packed_src.stat().st_size < 2048

        seq_1 = seq_dir / "shot_0001.png"
        seq_2 = seq_dir / "shot_0002.png"
        _write_png(seq_1, (0.8, 0.8, 0.1, 1.0), size=8)
        _write_png(seq_2, (0.1, 0.8, 0.8, 1.0), size=8)

        vse_1 = vse_dir / "plate_0001.png"
        vse_2 = vse_dir / "plate_0002.png"
        _write_png(vse_1, (0.7, 0.1, 0.7, 1.0), size=8)
        _write_png(vse_2, (0.2, 0.7, 0.7, 1.0), size=8)

        # OpenVDB sequence files
        vdb_1 = vdb_dir / "smoke_0001.vdb"
        vdb_2 = vdb_dir / "smoke_0002.vdb"
        vdb_1.write_bytes(b"VDB_FRAME_0001_PAYLOAD")
        vdb_2.write_bytes(b"VDB_FRAME_0002_PAYLOAD")

        # USD multi-layer + texture (tested via real pxr.UsdUtils.ComputeAllDependencies!)
        usd_tex = usd_dir / "usd_color.png"
        _write_png(usd_tex, (0.3, 0.6, 0.9, 1.0), size=8)
        (usd_dir / "sub" / "layer.usda").write_text(
            '#usda 1.0\ndef Material "UsdMat" {\n    asset inputs:file = @../usd_color.png@\n}\n',
            encoding="utf-8",
        )
        usd_root = usd_dir / "prop.usda"
        usd_root.write_text(
            '#usda 1.0\n(\n    subLayers = [@./sub/layer.usda@]\n)\ndef Xform "UsdProp" {}\n',
            encoding="utf-8",
        )

        # Verify pxr.UsdUtils.ComputeAllDependencies works natively inside Blender 5.3.1
        usd_direct_res = trace_usd_dependencies(usd_root)
        assert usd_direct_res.used_pxr is True, "expected pxr.UsdUtils.ComputeAllDependencies in Blender 5.3.1"
        assert len(usd_direct_res.files) == 3, usd_direct_res.files

        # Real Alembic archive exported natively by Blender
        abc_file = abc_dir / "mesh_anim.abc"
        bpy.ops.mesh.primitive_cube_add(size=0.5)
        bpy.ops.wm.alembic_export(filepath=str(abc_file), start=1, end=1, selected=True)
        assert abc_file.is_file() and abc_file.stat().st_size > 0

        # PointCache (both external & blendcache_main), GN bake, and Mantaflow fluid cache
        (cache_dir / "cloth_000001_00.bphys").write_bytes(b"BPHYSICS_EXT_0001")
        blendcache_main = src_dir / "blendcache_main"
        blendcache_main.mkdir(parents=True, exist_ok=True)
        (blendcache_main / "disk_000001_00.bphys").write_bytes(b"BPHYSICS_DISK_0001")
        (gn_bake_dir / "bake_0001.blob").write_bytes(b"GN_SIM_BAKE_0001")
        (fluid_dir / "data" / "fluid_data_0001.vdb").write_bytes(b"MANTAFLOW_DATA_0001")

        # Custom OCIO config + LUT
        ocio_cfg_src = _write_valid_ocio_config(ocio_dir)

        # Third-party font (copied into project fonts/)
        sample_font = _find_sample_font_file()
        proj_font = font_dir / ("custom_font" + sample_font.suffix.lower())
        shutil.copy2(sample_font, proj_font)

        # IES light profile
        ies_file = ies_dir / "studio_spot.ies"
        ies_file.write_text(
            "IESNA:LM-63-2002\nTILT=NONE\n1 1000 1.0 3 1 1 2 0.1 0.1 0.1\n1.0 1.0 10\n0 45 90\n0\n1000 700 100\n",
            encoding="utf-8",
        )

        # OSL shader + local #include header
        (osl_dir / "osl_helper.h").write_text(
            "color boost_color(color c) { return c * 0.75; }\n",
            encoding="utf-8",
        )
        osl_file = osl_dir / "custom_tint.osl"
        osl_file.write_text(
            '#include "osl_helper.h"\n'
            "shader custom_tint(color Cin = color(1, 0, 0), output color Cout = color(0)) {\n"
            "    Cout = boost_color(Cin);\n"
            "}\n",
            encoding="utf-8",
        )

        # External Audio
        wav_file = audio_dir / "sfx_click.wav"
        _write_wav(wav_file)

        # 2. Build Level-3 Leaf Library: lib_mat.blend (with UDIM 1001/1002 using relative // path!)
        bpy.ops.wm.read_factory_settings(use_empty=True)
        lib_mat_path = lib_dir / "lib_mat.blend"
        bpy.ops.wm.save_as_mainfile(filepath=str(lib_mat_path), compress=False)
        mat = bpy.data.materials.new("LibUDIMMat")
        mat.use_fake_user = True
        nt = _ensure_mat_node_tree(mat)
        bsdf = nt.nodes.get("Principled BSDF") or nt.nodes.new("ShaderNodeBsdfPrincipled")
        tex_node = nt.nodes.new("ShaderNodeTexImage")
        udim_img = bpy.data.images.load(str(udim_1001))
        udim_img.filepath = "//../textures/albedo.1001.png"
        udim_img.source = "TILED"
        udim_img.tiles.new(1002)
        tex_node.image = udim_img
        nt.links.new(tex_node.outputs["Color"], bsdf.inputs["Base Color"])
        bpy.ops.wm.save_as_mainfile(filepath=str(lib_mat_path), compress=False)

        # 3. Build Level-2 Intermediate Library: lib_asset.blend linking LibUDIMMat (relative link)
        bpy.ops.wm.read_factory_settings(use_empty=True)
        lib_asset_path = lib_dir / "lib_asset.blend"
        bpy.ops.wm.save_as_mainfile(filepath=str(lib_asset_path), compress=False)
        with bpy.data.libraries.load(str(lib_mat_path), link=True, relative=True) as (_df, dt):
            dt.materials = ["LibUDIMMat"]
        bpy.ops.mesh.primitive_cube_add(size=1.0)
        hero_obj = bpy.context.active_object
        hero_obj.name = "HeroAsset"
        hero_obj.data.materials.append(bpy.data.materials["LibUDIMMat"])
        bpy.ops.wm.save_as_mainfile(filepath=str(lib_asset_path), compress=False)

        # 4. Build Level-1 Main Scene: main.blend with ALL 9 categories + Library Override + Dirty Image
        bpy.ops.wm.read_factory_settings(use_empty=True)
        main_blend_path = src_dir / "main.blend"
        bpy.ops.wm.save_as_mainfile(filepath=str(main_blend_path), compress=False)

        # Category 6: Link HeroAsset via relative path + Library Override
        with bpy.data.libraries.load(str(lib_asset_path), link=True, relative=True) as (_df, dt):
            dt.objects = ["HeroAsset"]
        linked_hero = bpy.data.objects["HeroAsset"]
        bpy.context.scene.collection.objects.link(linked_hero)
        override_hero = linked_hero.override_create(remap_local_usages=True)
        override_hero.location = (1.5, -0.5, 0.75)

        # Local object for modifiers, caches, and shaders
        bpy.ops.mesh.primitive_plane_add(size=2.0)
        host_obj = bpy.context.active_object
        host_obj.name = "FXHost"

        # Category 1 + Smart Unpack-to-CAS: packed large texture (> threshold) & tiny packed (< threshold)
        fx_mat = bpy.data.materials.new("FXMat")
        fx_nt = _ensure_mat_node_tree(fx_mat)
        host_obj.data.materials.append(fx_mat)

        packed_big_img = bpy.data.images.load(str(big_packed_src))
        packed_big_img.name = "PackedHeroTex"
        packed_big_img.pack()
        n_big = fx_nt.nodes.new("ShaderNodeTexImage")
        n_big.image = packed_big_img

        packed_tiny_img = bpy.data.images.load(str(tiny_packed_src))
        packed_tiny_img.name = "PackedTinyTex"
        packed_tiny_img.pack()
        n_tiny = fx_nt.nodes.new("ShaderNodeTexImage")
        n_tiny.image = packed_tiny_img

        # Category 2: Image Sequence + VSE Image Strip
        seq_img = bpy.data.images.load(str(seq_1))
        seq_img.name = "ShotSeq"
        seq_img.source = "SEQUENCE"
        seq_img.filepath = "//seq/shot_0001.png"
        n_seq = fx_nt.nodes.new("ShaderNodeTexImage")
        n_seq.image = seq_img

        scene = bpy.context.scene
        scene.sequence_editor_create()
        se = scene.sequence_editor
        strips_api = getattr(se, "strips", None)
        if strips_api is None:
            strips_api = getattr(se, "sequences")
        img_strip = strips_api.new_image("VSEPlate", str(vse_1), channel=1, frame_start=1)
        img_strip.elements.append(vse_2.name)
        img_strip.directory = "//vse/"

        # Category 3: OpenVDB sequence
        vol_data = bpy.data.volumes.new("SmokeVol")
        vol_data.filepath = "//vdb/smoke_0001.vdb"
        vol_data.is_sequence = True
        vol_obj = bpy.data.objects.new("SmokeVolObj", vol_data)
        scene.collection.objects.link(vol_obj)

        # Category 4: USD & Alembic CacheFiles
        bpy.ops.cachefile.open(filepath=str(usd_root))
        bpy.ops.cachefile.open(filepath=str(abc_file))
        for cf in bpy.data.cache_files:
            cf.use_fake_user = True
            if cf.filepath.endswith(".usda"):
                cf.filepath = "//usd/prop.usda"
            elif cf.filepath.endswith(".abc"):
                cf.filepath = "//alembic/mesh_anim.abc"

        # Category 5: GN Bake + Mantaflow Fluid + External & Disk PointCache (blendcache_main)
        gn_mod = host_obj.modifiers.new("GNBake", "NODES")
        gn_mod.bake_directory = "//gn_bake"

        bpy.ops.mesh.primitive_cube_add(size=2.0)
        fluid_obj = bpy.context.active_object
        fluid_obj.name = "FluidDomainCube"
        fluid_mod = fluid_obj.modifiers.new("FluidDom", "FLUID")
        fluid_mod.fluid_type = "DOMAIN"
        fluid_mod.domain_settings.cache_type = "ALL"
        fluid_mod.domain_settings.cache_directory = "//fluid_cache"

        cloth_ext = host_obj.modifiers.new("ClothExt", "CLOTH")
        cloth_ext.point_cache.use_external = True
        cloth_ext.point_cache.filepath = "//caches"

        bpy.ops.mesh.primitive_plane_add(size=1.0)
        disk_obj = bpy.context.active_object
        disk_obj.name = "DiskCacheHost"
        cloth_disk = disk_obj.modifiers.new("ClothDisk", "CLOTH")
        cloth_disk.point_cache.use_disk_cache = True
        cloth_disk.point_cache.use_external = False

        # Category 8: Third-party Font + Builtin Font (builtin must be skipped!)
        bpy.ops.object.text_add()
        txt_obj = bpy.context.active_object
        txt_obj.name = "CustomFontText"
        custom_font = bpy.data.fonts.load(str(proj_font))
        custom_font.filepath = "//fonts/" + proj_font.name
        txt_obj.data.font = custom_font
        # Also ensure a text object keeps <builtin> font active in bpy.data.fonts
        bpy.ops.object.text_add()

        # Category 9: External IES + External OSL (+ #include) + External Audio
        ies_node = fx_nt.nodes.new("ShaderNodeTexIES")
        ies_node.mode = "EXTERNAL"
        ies_node.filepath = "//ies/studio_spot.ies"

        osl_node = fx_nt.nodes.new("ShaderNodeScript")
        osl_node.mode = "EXTERNAL"
        osl_node.filepath = "//osl/custom_tint.osl"

        snd = bpy.data.sounds.load(str(wav_file))
        snd.filepath = "//audio/sfx_click.wav"
        snd.use_fake_user = True

        # Pre-Flight flags: Cryptomatte + Compositor (Blender 5.3 compositing_node_group) + Texture Cache
        scene.render.engine = "CYCLES"
        if hasattr(scene.render, "use_texture_cache"):
            scene.render.use_texture_cache = True
        scene.view_layers[0].use_pass_cryptomatte_object = True
        scene.render.use_compositing = True
        comp_ng = bpy.data.node_groups.new("MainComp", "CompositorNodeTree")
        comp_ng.interface.new_socket(name="Image", in_out="OUTPUT", socket_type="NodeSocketColor")
        rl = comp_ng.nodes.new("CompositorNodeRLayers")
        out_n = comp_ng.nodes.new("NodeGroupOutput")
        comp_ng.links.new(rl.outputs["Image"], out_n.inputs["Image"])
        if hasattr(scene, "compositor_effects"):
            fx_slot = scene.compositor_effects.new("MainCompFX")
            fx_slot.node_group = comp_ng
            fx_slot.enable_for_render = True
        elif hasattr(scene, "compositing_node_group"):
            scene.compositing_node_group = comp_ng

        # Save main.blend BEFORE creating dirty unsaved image (so main.blend exists on disk)
        bpy.ops.wm.save_as_mainfile(filepath=str(main_blend_path), compress=False)
        main_sha_before, _ = sha256_file_and_size(main_blend_path)

        # Dirty unsaved painted image in LIVE memory (never saved to disk!)
        dirty_img = bpy.data.images.new("UnsavedPaint", width=16, height=16, alpha=True)
        dirty_img.pixels.foreach_set(
            np.tile(np.array([0.2, 0.8, 0.4, 1.0], dtype=np.float32), 16 * 16)
        )
        dirty_img.use_fake_user = True
        n_dirty = fx_nt.nodes.new("ShaderNodeTexImage")
        n_dirty.image = dirty_img
        assert dirty_img.is_dirty is True

        # 5. Execute trace_current_blend (Step 1 safe snapshot + background CLI tracer.py subprocess!)
        stage_dir_1 = root / "stage_run1"
        os.environ["OCIO"] = str(ocio_cfg_src)
        try:
            report1 = tracer.trace_current_blend(
                stage_dir_1,
                smart_unpack=True,
                smart_unpack_min_bytes=2048,
                in_process=False,
            )
            # Run a SECOND trace to verify Smart Unpack-to-CAS deterministic deduplication!
            stage_dir_2 = root / "stage_run2"
            report2 = tracer.trace_current_blend(
                stage_dir_2,
                smart_unpack=True,
                smart_unpack_min_bytes=2048,
                in_process=False,
            )
        finally:
            os.environ.pop("OCIO", None)

        # Prove live session & source main.blend were NEVER mutated!
        main_sha_after, _ = sha256_file_and_size(main_blend_path)
        assert main_sha_before == main_sha_after, "source main.blend on disk was mutated!"
        assert bpy.data.images["UnsavedPaint"].is_dirty is True, "live dirty image was mutated!"
        assert bpy.data.images["PackedHeroTex"].packed_file is not None, "live packed image was mutated!"

        assert report1["ok"] is True, report1
        pf = report1["preflight"]
        assert pf["missing_files"] == [], f"unexpected missing files: {pf['missing_files']}"
        assert pf["requires_osl"] is True, "failed to detect requires_osl=True"
        assert pf["has_cryptomatte"] is True, "failed to detect has_cryptomatte=True"
        assert pf["has_compositor"] is True, "failed to detect has_compositor=True"
        assert "UnsavedPaint" in pf["dirty_images_extracted"], pf
        assert len(pf["unpacked_assets"]) == 1, pf["unpacked_assets"]
        assert pf["unpacked_assets"][0]["datablock_name"] == "PackedHeroTex"
        # Smart Unpack-to-CAS deterministic SHA-256 across repeated runs
        assert (
            report1["preflight"]["unpacked_assets"][0]["sha256"]
            == report2["preflight"]["unpacked_assets"][0]["sha256"]
        )
        assert (
            report1["preflight"]["unpacked_assets"][0]["virtual_path"]
            == report2["preflight"]["unpacked_assets"][0]["virtual_path"]
        )

        # Verify Wave-0 manifest compliance & derived blender_tx exclusion
        manifest = json.loads(Path(report1["manifest_path"]).read_text(encoding="utf-8"))
        validate_manifest(manifest)
        assert manifest["ocio_config_path"] == "cas/ocio/config.ocio"
        manifest_vpaths = {e["virtual_path"] for e in manifest["entries"]}
        assert not any("blender_tx" in vp or vp.endswith(".tx") for vp in manifest_vpaths), manifest_vpaths
        assert any(".rayflock_tx" in note for note in manifest.get("preflight_notes", []))
        categories_present = {e["category"] for e in manifest["entries"]}
        expected_cats = {
            "blend", "linked_blend", "image", "udim", "sequence",
            "vdb", "alembic", "usd", "cache", "ocio", "font", "ies", "osl", "audio",
        }
        assert expected_cats.issubset(categories_present), (
            f"missing categories: {expected_cats - categories_present}"
        )

        # 6. DELETE THE ENTIRE ORIGINAL SOURCE PROJECT!
        shutil.rmtree(src_dir)
        assert not src_dir.exists()

        # 7. Materialize a brand-new relocated sandbox strictly from manifest.json + CAS blobs/
        sandbox_dir = root / "relocated_sandbox"
        relocated_main, relocated_ocio = tracer.materialize_sandbox_from_blobs(
            report1["manifest_path"], report1["blobs_dir"], sandbox_dir
        )
        assert (sandbox_dir / ".rayflock_tx").is_dir()
        assert relocated_ocio is not None and relocated_ocio.is_file()

        # Verify OCIO config loads cleanly inside relocated sandbox via PyOpenColorIO!
        loaded_ocio = ocio.Config.CreateFromFile(str(relocated_ocio))
        loaded_ocio.validate()
        proc_ocio = loaded_ocio.getProcessor("linear", "sRGB")
        assert len(proc_ocio.getDefaultCPUProcessor().applyRGB([0.5, 0.5, 0.5])) == 3

        # Also verify out-of-tree OCIO LUT rewriting loads cleanly via PyOpenColorIO!
        ext_ocio_root = root / "ext_ocio_test"
        (ext_ocio_root / "cfg" / "luts").mkdir(parents=True)
        (ext_ocio_root / "shared_luts").mkdir(parents=True)
        (ext_ocio_root / "cfg" / "luts" / "in_tree.spi1d").write_text(
            "Version 1\nFrom 0.0 1.0\nLength 2\nComponents 1\n{\n 0.0\n 1.0\n}\n",
            encoding="utf-8",
        )
        (ext_ocio_root / "shared_luts" / "out_tree.cube").write_text(
            "LUT_1D_SIZE 2\n0.0 0.0 0.0\n1.0 1.0 1.0\n",
            encoding="utf-8",
        )
        ext_cfg = ext_ocio_root / "cfg" / "config.ocio"
        ext_cfg.write_text(
            "\n".join([
                "ocio_profile_version: 2",
                "search_path: luts",
                "roles:",
                "  default: linear",
                "  scene_linear: linear",
                "displays:",
                "  sRGB:",
                "    - !<View> {name: Standard, colorspace: sRGB_ext}",
                "active_displays: [sRGB]",
                "active_views: [Standard]",
                "colorspaces:",
                "  - !<ColorSpace>",
                "    name: linear",
                "  - !<ColorSpace>",
                "    name: sRGB_ext",
                "    from_scene_reference: !<GroupTransform>",
                "      children:",
                "        - !<FileTransform> {src: in_tree.spi1d}",
                "        - !<FileTransform> {src: ../shared_luts/out_tree.cube}",
                "",
            ]),
            encoding="utf-8",
        )
        ext_res = trace_ocio_config(ext_ocio_root / "stage", explicit_config_path=ext_cfg)
        ext_sb = ext_ocio_root / "sb"
        for f in ext_res.files:
            dst = ext_sb / Path(*f.virtual_path.split("/"))
            dst.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(f.local_path, dst)
        shutil.rmtree(ext_ocio_root / "cfg")
        shutil.rmtree(ext_ocio_root / "shared_luts")
        ext_loaded = ocio.Config.CreateFromFile(str(ext_sb / ext_res.ocio_config_vpath))
        ext_loaded.validate()
        ext_proc = ext_loaded.getProcessor("linear", "sRGB_ext")
        assert len(ext_proc.getDefaultCPUProcessor().applyRGB([0.25, 0.5, 0.75])) == 3

        # 8. Open relocated main.blend in Blender 5.3.1 and prove ZERO missing assets!
        bpy.ops.wm.open_mainfile(filepath=str(relocated_main), load_ui=False, use_scripts=False)

        # Check all libraries (both direct lib_asset & transitive lib_mat!)
        assert len(bpy.data.libraries) == 2, [lib.filepath for lib in bpy.data.libraries]
        for lib in bpy.data.libraries:
            assert lib.filepath.startswith("//"), lib.filepath
            abs_lib = Path(bpy.path.abspath(lib.filepath, library=lib.library)).resolve()
            assert abs_lib.is_file(), f"missing library: {lib.name} -> {abs_lib}"
            assert abs_lib.is_relative_to(sandbox_dir), f"library escaped sandbox: {abs_lib}"

        # Check Library Override intact
        hero = bpy.data.objects.get("HeroAsset")
        assert hero is not None and hero.override_library is not None, "Library Override lost!"
        assert abs(hero.location.x - 1.5) < 1e-4 and abs(hero.location.y + 0.5) < 1e-4 and abs(hero.location.z - 0.75) < 1e-4
        assert hero.data is not None and len(hero.data.materials) == 1
        assert hero.data.materials[0].name == "LibUDIMMat"

        # Check UDIM 1001 & 1002 intact and inside relocated sandbox
        udims = [img for img in bpy.data.images if img.source == "TILED"]
        assert len(udims) == 1
        udim = udims[0]
        assert udim.filepath.startswith("//") and "<UDIM>" in udim.filepath, udim.filepath
        udim_abs_tpl = bpy.path.abspath(udim.filepath, library=udim.library)
        for tile_num in (1001, 1002):
            tp = Path(udim_abs_tpl.replace("<UDIM>", str(tile_num))).resolve()
            assert tp.is_file() and tp.is_relative_to(sandbox_dir), f"missing UDIM {tile_num}: {tp}"

        # Check Dirty unsaved image preserved & pixel-readable!
        reloaded_dirty = bpy.data.images.get("UnsavedPaint")
        assert reloaded_dirty is not None, "UnsavedPaint missing after reload"
        assert reloaded_dirty.source == "FILE" and reloaded_dirty.filepath.startswith("//cas/")
        dirty_abs = Path(bpy.path.abspath(reloaded_dirty.filepath)).resolve()
        assert dirty_abs.is_file() and dirty_abs.is_relative_to(sandbox_dir)
        reloaded_dirty.reload()
        px = np.empty(16 * 16 * 4, dtype=np.float32)
        reloaded_dirty.pixels.foreach_get(px)
        assert abs(float(px[0]) - 0.2) < 0.02 and abs(float(px[1]) - 0.8) < 0.02 and abs(float(px[2]) - 0.4) < 0.02, px[:4]

        # Check Smart Unpack-to-CAS unpacked PackedHeroTex and kept PackedTinyTex packed
        reloaded_big = bpy.data.images.get("PackedHeroTex")
        assert reloaded_big is not None and reloaded_big.packed_file is None
        assert reloaded_big.filepath.startswith("//cas/unpacked/images/")
        big_abs = Path(bpy.path.abspath(reloaded_big.filepath)).resolve()
        assert big_abs.is_file() and big_abs.is_relative_to(sandbox_dir)

        reloaded_tiny = bpy.data.images.get("PackedTinyTex")
        assert reloaded_tiny is not None and reloaded_tiny.packed_file is not None

        # Check Image Sequence + VSE Strip
        reloaded_seq = bpy.data.images.get("ShotSeq")
        assert reloaded_seq is not None and reloaded_seq.filepath.startswith("//cas/sequences/")
        seq_abs = Path(bpy.path.abspath(reloaded_seq.filepath)).resolve()
        assert seq_abs.is_file() and (seq_abs.parent / "shot_0002.png").is_file()

        se2 = bpy.context.scene.sequence_editor
        strips2 = getattr(se2, "strips_all", None)
        if strips2 is None:
            strips2 = getattr(se2, "sequences_all", ())
        vse_img_strips = [s for s in strips2 if s.type == "IMAGE"]
        assert len(vse_img_strips) == 1
        vse_dir_abs = Path(bpy.path.abspath(vse_img_strips[0].directory)).resolve()
        assert (vse_dir_abs / "plate_0001.png").is_file() and (vse_dir_abs / "plate_0002.png").is_file()

        # Check OpenVDB sequence
        vol2 = bpy.data.volumes["SmokeVol"]
        assert vol2.filepath.startswith("//cas/vdb/")
        vol_abs = Path(bpy.path.abspath(vol2.filepath)).resolve()
        assert vol_abs.is_file() and (vol_abs.parent / "smoke_0002.vdb").is_file()

        # Check USD (including sublayer + texture) & Alembic CacheFiles
        usd_checked = False
        abc_checked = False
        for cf in bpy.data.cache_files:
            cf_abs = Path(bpy.path.abspath(cf.filepath)).resolve()
            assert cf_abs.is_file() and cf_abs.is_relative_to(sandbox_dir), cf.filepath
            if cf_abs.suffix == ".usda":
                usd_checked = True
                assert (cf_abs.parent / "sub" / "layer.usda").is_file()
                assert (cf_abs.parent / "usd_color.png").is_file()
            elif cf_abs.suffix == ".abc":
                abc_checked = True
        assert usd_checked and abc_checked

        # Check GN Bake, Mantaflow Fluid, External PointCache & Disk blendcache_main externalization
        fx_host2 = bpy.data.objects["FXHost"]
        gn_abs = Path(bpy.path.abspath(fx_host2.modifiers["GNBake"].bake_directory)).resolve()
        assert (gn_abs / "bake_0001.blob").is_file() and gn_abs.is_relative_to(sandbox_dir)
        fluid_dom2 = bpy.data.objects["FluidDomainCube"].modifiers["FluidDom"].domain_settings
        fl_abs = Path(bpy.path.abspath(fluid_dom2.cache_directory)).resolve()
        assert (fl_abs / "data" / "fluid_data_0001.vdb").is_file() and fl_abs.is_relative_to(sandbox_dir), (
            f"fluid cache check failed: cache_directory={fluid_dom2.cache_directory!r}, fl_abs={fl_abs}"
        )
        pc_ext_abs = Path(bpy.path.abspath(fx_host2.modifiers["ClothExt"].point_cache.filepath)).resolve()
        assert (pc_ext_abs / "cloth_000001_00.bphys").is_file() and pc_ext_abs.is_relative_to(sandbox_dir)

        disk_host2 = bpy.data.objects["DiskCacheHost"]
        disk_pc = disk_host2.modifiers["ClothDisk"].point_cache
        assert disk_pc.use_external is True
        pc_disk_abs = Path(bpy.path.abspath(disk_pc.filepath)).resolve()
        assert (pc_disk_abs / "disk_000001_00.bphys").is_file() and pc_disk_abs.is_relative_to(sandbox_dir)

        # Check Third-party Font & Builtin Font skip
        custom_fonts = [f for f in bpy.data.fonts if f.filepath != "<builtin>"]
        assert len(custom_fonts) == 1
        font_abs = Path(bpy.path.abspath(custom_fonts[0].filepath)).resolve()
        assert font_abs.is_file() and font_abs.is_relative_to(sandbox_dir)

        # Check IES, OSL (+ #include header), and Audio
        fx_nt2 = bpy.data.materials["FXMat"].node_tree
        ies_nodes = [n for n in fx_nt2.nodes if n.type == "TEX_IES"]
        osl_nodes = [n for n in fx_nt2.nodes if n.type == "SCRIPT"]
        assert len(ies_nodes) == 1 and len(osl_nodes) == 1
        ies_abs = Path(bpy.path.abspath(ies_nodes[0].filepath)).resolve()
        assert ies_abs.is_file() and ies_abs.is_relative_to(sandbox_dir)
        osl_abs = Path(bpy.path.abspath(osl_nodes[0].filepath)).resolve()
        assert osl_abs.is_file() and (osl_abs.parent / "osl_helper.h").is_file()
        assert osl_abs.is_relative_to(sandbox_dir)

        assert len(bpy.data.sounds) == 1
        snd_abs = Path(bpy.path.abspath(bpy.data.sounds[0].filepath)).resolve()
        assert snd_abs.is_file() and snd_abs.is_relative_to(sandbox_dir)

        # 9. Verify library cycle detection gracefully terminates on cyclic graph
        order, cycles, cyclic_nodes = tracer.topological_sort_bottom_up(
            "main", {"main": ["a"], "a": ["b"], "b": ["a"]}
        )
        assert len(cycles) == 1 and "a" in cyclic_nodes and "b" in cyclic_nodes
        assert order[-1] == "main"

        # 10. Verify direct CLI invocation of tracer.py on relocated main.blend + MovieClip & packed audio/font Smart Unpack!
        cli_src = root / "cli_extra"
        cli_src.mkdir(parents=True)
        mc_1 = cli_src / "clip_0001.png"
        mc_2 = cli_src / "clip_0002.png"
        _write_png(mc_1, (0.4, 0.4, 0.9, 1.0), size=8)
        _write_png(mc_2, (0.9, 0.4, 0.4, 1.0), size=8)
        p_wav = cli_src / "packed_audio.wav"
        _write_wav(p_wav, samples=2000)
        p_font = cli_src / ("packed_font" + sample_font.suffix.lower())
        shutil.copy2(sample_font, p_font)

        bpy.ops.wm.read_factory_settings(use_empty=True)
        cli_blend = cli_src / "cli_test.blend"
        bpy.ops.wm.save_as_mainfile(filepath=str(cli_blend), compress=False)
        mc = bpy.data.movieclips.load(str(mc_1))
        mc.filepath = "//clip_0001.png"
        mc.use_fake_user = True
        psnd = bpy.data.sounds.load(str(p_wav))
        psnd.use_fake_user = True
        psnd.pack()
        pfn = bpy.data.fonts.load(str(p_font))
        pfn.use_fake_user = True
        pfn.pack()
        bpy.ops.wm.save_as_mainfile(filepath=str(cli_blend), compress=False)

        cli_stage = root / "cli_stage"
        env_cli = {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")}
        cli_proc = subprocess.run(
            [
                bpy.app.binary_path,
                "--background",
                "--factory-startup",
                "--disable-autoexec",
                "--python-exit-code",
                "1",
                "--python",
                str(_THIS_DIR / "tracer.py"),
                "--",
                "--blend",
                str(cli_blend),
                "--output-dir",
                str(cli_stage),
                "--smart-unpack",
                "--smart-unpack-min-bytes",
                "512",
            ],
            env=env_cli,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            timeout=120,
        )
        assert cli_proc.returncode == 0, cli_proc.stdout
        trace_lines = [
            json.loads(line[len(tracer.TRACE_JSON_MARKER) :])
            for line in cli_proc.stdout.splitlines()
            if line.startswith(tracer.TRACE_JSON_MARKER)
        ]
        assert len(trace_lines) == 1 and trace_lines[0]["ok"] is True, cli_proc.stdout
        unpacked_types = {u["datablock_type"] for u in trace_lines[0]["preflight"]["unpacked_assets"]}
        assert {"sound", "font"}.issubset(unpacked_types), unpacked_types
        raw_manifest = Path(trace_lines[0]["manifest_path"]).read_bytes()
        cli_manifest = json.loads(raw_manifest)
        validate_manifest(cli_manifest)
        assert raw_manifest == canonical_manifest_bytes(trace_lines[0]["manifest"])
        assert hashlib.sha256(raw_manifest).hexdigest() == trace_lines[0]["manifest_sha256"] == trace_lines[0]["manifest_hash"]

        # Remove part of the dependency closure, then exercise both CLI modes.
        mc_1.unlink()
        mc_2.unlink()
        for diagnostic in (False, True):
            stage = root / ("inspection" if diagnostic else "rejected")
            reply = root / "result.json"
            args = [*cli_proc.args, "--output-dir", str(stage), "--json-out", str(reply)]
            if diagnostic:
                args.append("--allow-missing")
            attempt = subprocess.run(args, env=env_cli, stdout=subprocess.PIPE,
                                     stderr=subprocess.STDOUT, text=True, timeout=120)
            assert (attempt.returncode == 0) == diagnostic, attempt.stdout
            report = json.loads(reply.read_bytes())
            assert report == next(json.loads(line[len(tracer.TRACE_JSON_MARKER):])
                                  for line in attempt.stdout.splitlines()
                                  if line.startswith(tracer.TRACE_JSON_MARKER))
            assert report["ok"] is diagnostic and report["missing_assets"], report
            assert any("clip_0001.png" in item for item in report["missing_assets"]), report
            if diagnostic:
                assert any(note.startswith("MISSING:") for note in report["manifest"]["preflight_notes"])
            else:
                assert report["error_code"] == "INCOMPLETE_CLOSURE"
                assert "manifest_path" not in report and not (stage / "manifest.json").exists()

        # Delete source and verify relocated CLI sandbox opens with MovieClip + unpacked audio & font!
        shutil.rmtree(cli_src)
        cli_sb = (root / "cli_sandbox").resolve()
        cli_main, _ = tracer.materialize_sandbox_from_blobs(
            trace_lines[0]["manifest_path"], trace_lines[0]["blobs_dir"], cli_sb
        )
        bpy.ops.wm.open_mainfile(filepath=str(cli_main), load_ui=False, use_scripts=False)
        assert len(bpy.data.movieclips) == 1
        mc_abs = Path(bpy.path.abspath(bpy.data.movieclips[0].filepath)).resolve()
        assert mc_abs.is_file() and (mc_abs.parent / "clip_0002.png").is_file()
        assert len(bpy.data.sounds) == 1 and bpy.data.sounds[0].packed_file is None
        assert Path(bpy.path.abspath(bpy.data.sounds[0].filepath)).resolve().is_file()
        unpacked_fonts = [f for f in bpy.data.fonts if f.filepath != "<builtin>"]
        assert len(unpacked_fonts) == 1 and unpacked_fonts[0].packed_file is None
        assert Path(bpy.path.abspath(unpacked_fonts[0].filepath)).resolve().is_file()

        print("RAYFLOCK_STREAM_K_E2E_OK", flush=True)


class TestBlenderEndToEnd(unittest.TestCase):
    @unittest.skipUnless(IN_BLENDER or shutil.which(BLENDER_EXE), "Blender binary required")
    def test_full_9_category_closure_and_relocation(self):
        if IN_BLENDER:
            _run_blender_e2e_suite()
        else:
            env = {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")}
            with tempfile.TemporaryDirectory(prefix="rf_stream_k_home_") as fake_home:
                env["HOME"] = fake_home
                cmd = [
                    BLENDER_EXE,
                    "--background",
                    "--factory-startup",
                    "--disable-autoexec",
                    "--python-exit-code",
                    "1",
                    "--python",
                    str(Path(__file__).resolve()),
                    "--",
                    "--blender-e2e-only",
                ]
                proc = subprocess.run(
                    cmd,
                    env=env,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.STDOUT,
                    text=True,
                    timeout=180,
                )
            self.assertEqual(proc.returncode, 0, proc.stdout)
            self.assertIn("RAYFLOCK_STREAM_K_E2E_OK", proc.stdout)


def _main() -> int:
    argv = sys.argv
    if "--" in argv:
        script_args = argv[argv.index("--") + 1 :]
    else:
        script_args = argv[1:] if not IN_BLENDER else []

    if "--blender-e2e-only" in script_args:
        _run_blender_e2e_suite()
        return 0

    suite = unittest.defaultTestLoader.loadTestsFromModule(sys.modules[__name__])
    runner = unittest.TextTestRunner(verbosity=2)
    result = runner.run(suite)
    return 0 if result.wasSuccessful() else 1


if __name__ == "__main__":
    sys.exit(_main())
