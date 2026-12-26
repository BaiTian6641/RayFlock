# SPDX-License-Identifier: GPL-3.0-or-later
"""blender -b --factory-startup --disable-autoexec --python-exit-code 1 -P blender/extension/tests/test_extension.py"""

import hashlib
import os
from pathlib import Path
import socket
import struct
import sys
import json
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import patch

try:
    import bpy
except ImportError:
    raise unittest.SkipTest("Run these tests in Blender") from None

from mathutils import Matrix

sys.dont_write_bytecode = True
sys.path[:0] = [str(Path(__file__).resolve().parents[2]), str(Path(__file__).resolve().parent)]
import extension
from extension import diff_capture, ipc_client, live_view, operators, preflight, projection, rfvf
from mock_companion import DIGEST, PAYLOAD, Peer, TOKEN


class Contracts(unittest.TestCase):
    def test_header_and_fence(self):
        self.assertEqual(rfvf.HEADER.size, 36)
        wire = bytes.fromhex("52465646 01020400 12345678 123456789abcdef0 00000001 00000008 "
                             "0002 0002 0000014d") + PAYLOAD
        f = rfvf.parse_frame(wire, 1)
        self.assertEqual((f.epoch, f.rev, f.elapsed_ms), (0x12345678, 0x123456789ABCDEF0, 333))
        self.assertEqual(f.payload, PAYLOAD)
        for bad in (wire[:35], wire[:-1], b"BAD!" + wire[4:], wire[:4] + b"\x02" + wire[5:],
                    wire[:5] + b"\x00" + wire[6:], wire[:6] + b"\x10" + wire[7:],
                    wire[:5] + b"\xff" + wire[6:], wire[:7] + b"\x01" + wire[8:]):
            with self.assertRaises(ValueError):
                rfvf.parse_frame(bad)
        self.assertEqual(rfvf.MAX_PAYLOAD, 64 << 20)
        with patch.object(rfvf, "MAX_PAYLOAD", len(PAYLOAD)):
            for codec in range(1, 5):
                valid = wire[:5] + bytes([codec, 15]) + wire[7:]
                self.assertEqual(rfvf.parse_frame(valid).flags, 15)
                with self.assertRaises(ValueError):
                    rfvf.parse_frame(valid + b"x")
        fence = rfvf.FrameFence()
        self.assertTrue(fence.accept(f))
        self.assertTrue(fence.accept(rfvf.parse_frame(wire[:23] + b"\x05" + wire[24:])))
        self.assertFalse(fence.accept(f))
        fence.advance(f.epoch, f.rev + 1)
        self.assertFalse(fence.accept(f))
        self.assertTrue(fence.accept(rfvf.Frame(1, 2, 1, 0, f.epoch+1, 1, 1, 1, 2, 2, 0, PAYLOAD)))
        self.assertFalse(fence.accept(f))

    def test_projection(self):
        obj = bpy.context.scene.camera
        patch = projection.camera_patch(obj)
        self.assertEqual(patch["sensor_width"], obj.data.sensor_width)
        self.assertEqual(patch["matrix_world"][3], obj.matrix_world[0][3])
        self.assertFalse(patch["follow_view3d"])
        space = SimpleNamespace(lens=54.0, clip_start=0.03, clip_end=999.0)
        data = obj.data.copy()
        test_camera = bpy.data.objects.new("TestProjection", data)
        try:
            data.sensor_width = 72.0
            data.sensor_fit = "AUTO"
            data.lens = space.lens
            data.shift_x, data.shift_y = -0.2, 0.13
            data.ortho_scale = 5.5
            for data.type in ("ORTHO", "PERSP"):
                for width, height in [(640, 360), (360, 640)]:
                    matrix = test_camera.calc_matrix_camera(
                        bpy.context.evaluated_depsgraph_get(), x=width, y=height)
                    rv = SimpleNamespace(view_matrix=Matrix.Translation((3, 2, 1)),
                                         view_perspective=data.type, window_matrix=matrix)
                    patch = projection.viewport_patch(space, rv)
                    self.assertAlmostEqual(patch["lens_mm"], space.lens, places=4)
                    self.assertEqual(patch["sensor_width"], 72.0)
                    self.assertEqual(patch["clip_start"], space.clip_start)
                    self.assertEqual(patch["clip_end"], space.clip_end)
                    self.assertAlmostEqual(patch["shift_x"], data.shift_x, places=5)
                    self.assertAlmostEqual(patch["shift_y"], data.shift_y, places=5)
                    self.assertEqual(patch["matrix_world"][3::4], [-3, -2, -1, 1])
                    if data.type == "ORTHO":
                        self.assertAlmostEqual(patch["ortho_scale"], data.ortho_scale, places=5)
        finally:
            bpy.data.objects.remove(test_camera)
            bpy.data.cameras.remove(data)

    def test_region_sampling(self):
        area = next(a for a in bpy.context.screen.areas if a.type == "VIEW_3D")
        space = area.spaces.active
        capture = diff_capture.Capture(bpy.context.scene, area, True, SimpleNamespace(image=None))
        # Read Blender's existing matrices. RegionView3D.update() requires
        # an active GPU draw context, unavailable in background mode.
        capture.sample(0.0)
        first = capture.flush("sid", 0.1)
        self.assertEqual(first["camera"]["sensor_width"], 72.0)
        self.assertAlmostEqual(first["camera"]["lens_mm"], space.lens, places=4)
        self.assertTrue(first["camera"]["follow_view3d"])
        self.assertEqual(first["camera"]["matrix_world"],
                         projection.row_major(space.region_3d.view_matrix.inverted()))
        capture.sample(0.2)
        self.assertIsNone(capture.flush("sid", 0.3))

    def test_credentials(self):
        for url in ("http://localhost:80", "https://127.0.0.1:99", "http://10.0.0.1:99",
                    "http+unix://relative", "http://127.0.0.1:123/token"):
            with self.assertRaises(ValueError):
                ipc_client.CompanionClient(url, TOKEN)
        for token in ("", "abc\r\nx: 1"):
            with self.assertRaises(ValueError):
                ipc_client.CompanionClient("http://127.0.0.1:1", token)

    def test_auto_discovery(self):
        with tempfile.TemporaryDirectory() as home, patch.dict(
                os.environ, HOME=home, XDG_CONFIG_HOME=home + "/xdg", APPDATA=home + "/app"):
            config = Path(home) / ("app" if os.name == "nt" else "xdg") / "rayflock/companion.json"
            config.parent.mkdir(parents=True)
            with Peer().serve(False, True) as peer:
                config.write_bytes(peer.discovery.read_bytes())
                config.chmod(0o600)
                client = ipc_client.CompanionClient.from_file()
                self.assertEqual(peer.run(client.health())["status"], "ok")
                if os.name == "posix":
                    config.chmod(0o644)
                    with self.assertRaises(PermissionError):
                        ipc_client.CompanionClient.from_file()
                    config.unlink()
                    config.symlink_to(peer.discovery)
                    with self.assertRaises(OSError):
                        ipc_client.CompanionClient.from_file()

    def test_scripts_directory_precedence(self):
        with tempfile.TemporaryDirectory() as root:
            paths = [Path(root) / name / "asset_tracer/tracer.py" for name in ("pref", "env")]
            for script in paths:
                script.parent.mkdir(parents=True)
                script.touch()
            pref, env = [script.parents[1] for script in paths]
            with patch.dict(os.environ, RAYFLOCK_BLENDER_SCRIPTS=str(env)):
                self.assertEqual(preflight._tracer_path(str(pref)), paths[0].resolve())
                self.assertEqual(preflight._tracer_path(""), paths[1].resolve())
                with self.assertRaises(ValueError):
                    preflight._tracer_path("//scripts")

    def round_trip(self, unix, paired=False):
        peer = Peer()
        try:
            with peer.serve(unix, paired):
                client = ipc_client.CompanionClient.from_file("", peer.discovery)
                bad = ipc_client.CompanionClient(peer.endpoint, "other")
                with self.assertRaisesRegex(ipc_client.IPCError, "401"):
                    peer.run(bad.health())
                self.assertEqual(peer.run(client.health())["status"], "ok")
                self.assertEqual(peer.run(client.cluster_status())["ready_workers"], 1)
                self.assertEqual(peer.run(client.jobs(limit=3))[0]["job_id"], "j1")
                session = peer.run(client.start_session({"manifest_hash": DIGEST}))
                sid = session["session_id"]
                self.assertIsNone(peer.run(client.frame(sid)))
                ack = peer.run(client.push_diff({"session_id": sid, "epoch": 2, "rev": 1,
                                                  "class": "HOT", "samples": 8}))
                self.assertTrue(ack["queued"])
                frame = peer.run(client.frame(sid))
                self.assertEqual((frame.seq, frame.payload), (1, PAYLOAD))
                for inline in (True, False):
                    response = peer.run(client.frame(sid, raw=False, include_payload=inline))
                    self.assertEqual("payload_base64" in response, inline)
                    self.assertEqual(rfvf.parse_poll(response), frame)
                self.assertIsNone(peer.run(client.frame(sid, since_seq=1)))
                self.assertTrue(peer.run(client.stop_session(sid))["stopped"])
                self.assertTrue(peer.run(client.stop_session(sid, delete=True))["stopped"])
        except PermissionError as error:
            if paired or hasattr(peer, "discovery"):
                raise
            self.skipTest(f"Local bind denied · {error}")

    def test_loopback_listener(self):
        self.round_trip(False)

    @unittest.skipUnless(hasattr(socket, "AF_UNIX"), "Unix sockets unavailable")
    def test_unix_listener(self):
        self.round_trip(True)

    def test_http_over_socketpair(self):
        for unix in (True, False):
            with self.subTest(unix=unix):
                self.round_trip(unix, True)

    def test_poll_deadline(self):
        with Peer().serve(True, True) as peer:
            operation = ipc_client.CompanionClient(peer.endpoint, TOKEN).frame("s1")
            start = time.monotonic()
            next(operation)
            self.assertLess(time.monotonic() - start, 0.1)
            with self.assertRaises(TimeoutError):
                while True:
                    time.sleep(0.005)
                    next(operation)
            self.assertLess(time.monotonic() - start, 0.55)


class BlenderTests(unittest.TestCase):
    def setUp(self):
        self.scene = bpy.context.scene
        self.view = live_view.LiveView(None, "IMAGE_EDITOR")
        self.addCleanup(self.view.close)

    def test_register(self):
        for _ in range(2):
            extension.register()
            try:
                self.assertTrue(hasattr(bpy.types, "RAYFLOCK_PT_view"))
                self.assertEqual(bpy.types.RAYFLOCK_PT_render.bl_context, "render")
                self.assertIn(operators.load_pre, bpy.app.handlers.load_pre)
                self.assertEqual(bpy.ops.rayflock.preflight(), {"FINISHED"})
            finally:
                extension.unregister()
            self.assertNotIn(operators.load_pre, bpy.app.handlers.load_pre)
            self.assertFalse(hasattr(bpy.types, "RAYFLOCK_PT_view"))

    def test_operator_lifecycle(self):
        extension.register()
        self.addCleanup(extension.unregister)
        addon = bpy.context.preferences.addons.new()
        addon.module = extension.__name__
        self.addCleanup(bpy.context.preferences.addons.remove, addon)
        state = operators.runtime

        def pump_until(finished, timeout=3):
            deadline = time.monotonic() + timeout
            while not finished():
                interval = operators._tick()
                peer.pump()
                self.assertFalse(state.error, state.error)
                if interval is None:
                    bpy.app.timers.unregister(operators._tick)
                    self.assertTrue(finished())
                self.assertLess(time.monotonic(), deadline, peer.log[-4:])
                time.sleep(0.002)

        with Peer().serve(True, True) as peer:
            config = peer.discovery.parent / "rayflock/companion.json"
            config.parent.mkdir()
            config.write_bytes(peer.discovery.read_bytes())
            config.chmod(0o600)
            self.enterContext(patch.dict(os.environ, XDG_CONFIG_HOME=str(config.parents[1]),
                                         APPDATA=str(config.parents[1])))
            self.assertEqual(bpy.ops.rayflock.connect(), {"FINISHED"})
            pump_until(lambda: not state.task)
            self.assertIn("1 of 1 ready", state.fleet)
            self.assertEqual(state.manager_url, "https://manager:8443")
            self.addCleanup(setattr, self.scene.render, "engine", self.scene.render.engine)
            self.scene.render.engine = "CYCLES"
            ink = bpy.data.images.new("Paint", 2, 2)
            self.addCleanup(bpy.data.images.remove, ink)
            ink.use_fake_user = True
            ink.pixels[:] = [1, 0, 0, 1] * 4
            for mode in ("STILL_SINGLE", "STILL_CLUSTER_CYCLES", "ANIMATION_POOL", "RENDER_SET"):
                if mode == "RENDER_SET":
                    extra = self.scene.view_layers.new("Second Layer")
                    self.addCleanup(self.scene.view_layers.remove, extra)
                self.assertEqual(bpy.ops.rayflock.submit(mode=mode), {"FINISHED"})
                pump_until(lambda: not state.task, timeout=60)
                method, path, data = peer.log[-1]
                self.assertEqual((method, path), ("POST", "/jobs/submit"))
                self.assertEqual(data["spec"]["cas_hashes"], [DIGEST])
                self.assertFalse(data["allow_autoexec"])
                if mode == "RENDER_SET":
                    self.assertIn("render_set", data["spec"]["tags"])
                    sibling = peer.log[-2][2]["spec"]
                    self.assertNotEqual(sibling["view_layer"], data["spec"]["view_layer"])
                    self.assertEqual(sibling["tags"]["group"], data["spec"]["tags"]["group"])
                else:
                    self.assertEqual(data["mode"], mode)
            self.assertEqual(bpy.ops.rayflock.start_live(), {"FINISHED"})
            pump_until(lambda: state.live.view.image is not None, timeout=60)
            self.assertEqual(tuple(state.live.view.image.size), (2, 2))
            self.scene.camera.data.lens += 2
            pump_until(lambda: state.live.seq == 2)
            self.assertEqual(bpy.ops.rayflock.force_resync(), {"FINISHED"})
            pump_until(lambda: sum(p == "/sessions/start" for _, p, _ in peer.log) == 2
                       and state.live.seq == 1, timeout=60)
            self.assertEqual(bpy.ops.rayflock.stop_live(), {"FINISHED"})
            pump_until(lambda: not state.live and not state.task)
            self.assertEqual(peer.log[-1][1], "/sessions/s1/stop")
            self.assertFalse(bpy.app.timers.is_registered(operators._tick))
            self.assertNotIn("RayFlock Live", bpy.data.images)
            self.assertTrue(ink.is_dirty)
            for _, path, body in peer.log:
                if path == "/cas/upload-manifest":
                    self.assertEqual(body["main_blend_path"], "main.blend")
                    self.assertEqual({f["category"] for f in body["files"]}, {"blend", "image"})
                    for file in body["files"]:
                        blob = Path(file["local_path"])
                        self.assertEqual(blob.parts[-3:-1], ("blobs", blob.name[:2]))
                        self.assertFalse(blob.exists())

    def test_diff_capture(self):
        scene = self.scene
        obj = scene.objects["Cube"]
        material = bpy.data.materials.new("RF Material")
        if not material.node_tree:
            material.use_nodes = True
        obj.data.materials.append(material)
        self.addCleanup(bpy.data.materials.remove, material)
        bpy.context.view_layer.update()
        capture = diff_capture.Capture(scene, None, False, self.view, epoch=3, rev=4)
        capture.start()
        self.addCleanup(capture.close)
        self.assertIn(capture._depsgraph, bpy.app.handlers.depsgraph_update_post)
        capture.sample(0)
        self.assertEqual(capture.flush("s", 0.10)["rev"], 5)
        for index in range(1, 6):
            obj.location.x = index
            bpy.context.view_layer.update()
            capture.sample(index * 0.02 + 0.1)
            self.assertIsNone(capture.flush("s", index * 0.02 + 0.1))
        hot = capture.flush("s", 0.3)
        self.assertEqual(hot["objects"][0]["matrix_world"][3], 5)
        self.assertEqual((hot["epoch"], hot["rev"], hot["class"]), (3, 6, "HOT"))
        material.node_tree.nodes["Principled BSDF"].inputs["Roughness"].default_value = 0.13
        scene.camera.data.lens = 58.0
        scene.world.node_tree.nodes["Background"].inputs["Strength"].default_value = 2.0
        scene.objects["Light"].data.energy = 378.0
        bpy.context.view_layer.update()
        capture.sample(0.4)
        hot = capture.flush("s", 0.5)
        self.assertEqual(set(hot), {"session_id", "epoch", "rev", "class", "camera",
                                    "resolution_x", "resolution_y", "lights", "shader_inputs", "world"})
        self.assertEqual(hot["class"], "HOT")
        self.assertEqual(hot["camera"]["lens_mm"], 58.0)
        self.assertEqual(hot["world"]["strength"], 2.0)
        self.assertEqual(hot["lights"][0]["energy"], 378.0)
        self.assertAlmostEqual(hot["shader_inputs"][0]["value"], 0.13)
        # Exercise the existing worker validator after a real JSON round trip.
        from live_session.patches import apply_diff
        apply_diff(scene, json.loads(json.dumps(hot, allow_nan=False)), Path.cwd())
        self.assertIsNone(capture.flush("s", 0.6))
        scene.frame_set(scene.frame_current + 1)
        self.assertTrue(capture.frame_changed)
        capture.sample(0.6)
        warm = capture.flush("s", 0.7)
        self.assertEqual((warm["class"], warm["frame"]), ("WARM", scene.frame_current))
        material.node_tree.nodes.new("ShaderNodeValue")
        bpy.context.view_layer.update()
        capture.sample(0.8)
        self.assertEqual(capture.flush("s", 0.9)["class"], "RESYNC")
        obj.data.vertices[0].co.x += 1
        obj.data.update()
        bpy.context.view_layer.update()
        capture.sample(1.0)
        self.assertEqual(capture.flush("s", 1.1)["class"], "RESYNC")
        image = bpy.data.images.new("RF added", 4, 4)
        self.addCleanup(bpy.data.images.remove, image)
        capture.sample(2)
        self.assertEqual(capture.flush("s", 2.1)["class"], "RESYNC")

    def test_preflight_matrix_snapshot(self):
        scene = self.scene
        layer = bpy.context.view_layer
        layer.use_pass_cryptomatte_object = True
        self.addCleanup(setattr, layer, "use_pass_cryptomatte_object", False)
        scene.cycles.shading_system = True
        self.addCleanup(setattr, scene.cycles, "shading_system", False)
        im = bpy.data.images.new("Unsaved ink", 2, 2)
        im.pixels[0] = 0.4
        info = preflight.inspect_scene(scene, version=(5, 3, 0))
        bpy.data.images.remove(im)
        self.assertTrue(info.cryptomatte and info.osl)
        self.assertIn("Unsaved ink", info.dirty_images)
        self.assertTrue(any("5.3.0" in note for note in info.notes))
        job = preflight.job_request(scene, scene.camera, layer, "STILL_CLUSTER_CYCLES", "STRICT", info)
        self.assertEqual(job["mode"], "STILL_SINGLE")
        self.assertTrue(job["spec"]["has_cryptomatte"])
        self.assertTrue(job["requires_osl"])
        extra = scene.view_layers.new("Another Layer")
        self.addCleanup(scene.view_layers.remove, extra)
        self.assertEqual(len(list(preflight.render_matrix([scene]))), 2)
        path = bpy.data.filepath
        with tempfile.TemporaryDirectory() as folder:
            request = preflight.upload_request(folder, info.notes)
            self.assertTrue(Path(request["files"][0]["local_path"]).is_file())
            self.assertEqual(bpy.data.filepath, path)
            manifest = json.loads((Path(folder) / "manifest.json").read_text())
            self.assertEqual(request["main_blend_path"], manifest["main_blend_path"])
            for entry, file in zip(manifest["entries"], request["files"], strict=True):
                self.assertEqual(entry["virtual_path"], file["virtual_path"])
                self.assertEqual(entry["sha256"], hashlib.sha256(Path(file["local_path"]).read_bytes()).hexdigest())
            Path(request["files"][0]["local_path"]).unlink()
            with self.assertRaisesRegex(ValueError, "staged asset"):
                preflight._traced_request(Path(folder).resolve(), [], preflight._load_tracer(
                    preflight._tracer_path("")), {"ok": True, "preflight": {"missing_files": []}})

    def test_standalone_dirty_snapshot(self):
        hdr = bpy.data.images.new("HDR", 4, 4, alpha=True, float_buffer=True)
        self.addCleanup(bpy.data.images.remove, hdr)
        hdr.use_fake_user = True
        hdr.pixels[:] = [2.25, 0.25, 0.75, 1] * 16
        image = bpy.data.images.new("Standalone paint", 4, 4, alpha=True)
        self.addCleanup(bpy.data.images.remove, image)
        image.use_fake_user = True
        image.pixels[:] = [1, 0, 0, 1] * 16
        image.pack()
        original = bytes(image.packed_file.data)
        image.pixels[:] = [0, 1, 0, 1] * 16
        with tempfile.TemporaryDirectory() as folder, patch.object(preflight, "_tracer_path", return_value=None):
            request = preflight.upload_request(folder, [])
            self.assertTrue(image.is_dirty)
            self.assertEqual(bytes(image.packed_file.data), original)
            self.assertTrue(hdr.is_dirty)
            main, *assets = request["files"]
            self.assertEqual([a["category"] for a in assets], ["image", "image"])
            with bpy.data.libraries.load(main["local_path"], link=False) as (_, loaded):
                loaded.images = [image.name, hdr.name]
            traced, linear = loaded.images
            self.addCleanup(bpy.data.images.remove, traced)
            self.addCleanup(bpy.data.images.remove, linear)
            self.assertFalse(traced.packed_file)
            self.assertEqual({Path(bpy.path.abspath(im.filepath)).resolve() for im in loaded.images},
                             {Path(asset["local_path"]) for asset in assets})
            self.assertEqual(list(traced.pixels[:]), [0, 1, 0, 1] * 16)
            self.assertEqual(list(linear.pixels[:]), list(hdr.pixels[:]))

    def test_missing_asset_rejected(self):
        image = bpy.data.images.new("Missing texture", 2, 2)
        self.addCleanup(bpy.data.images.remove, image)
        image.use_fake_user = True
        image.source = "FILE"
        image.filepath = "//missing-texture.png"
        with tempfile.TemporaryDirectory() as folder:
            with self.assertRaisesRegex(ValueError, "missing-texture"):
                preflight.upload_request(folder, [])
            with patch.object(preflight, "_tracer_path", return_value=None):
                with self.assertRaisesRegex(ValueError, "missing-texture"):
                    preflight.upload_request(folder, [])

    def test_linear_display(self):
        values = struct.pack("<8e", 0.5, 1, 2, 1, 4, 0.25, 0, 1)
        stored = struct.pack("<IBI", 0xFD2FB528, 0xA0, len(values))
        stored += ((len(values) << 3) | 1).to_bytes(3, "little") + values
        frames = [stored, values]
        try:
            import zstandard
            frames.append(zstandard.ZstdCompressor().compress(values))
        except ImportError:
            pass
        for data in frames:
            self.view.display(rfvf.Frame(1, 3, 5, 0, 1, 1, 8, 8, 1, 2, 30, data))
            image = self.view.image
            self.assertTrue(image.is_float and image.use_view_as_render)
            self.assertTrue(image.is_runtime_data)
            self.assertEqual(image.alpha_mode, "PREMUL")
            self.assertEqual(list(image.pixels[:4]), [4, 0.25, 0, 1])
            self.assertEqual(list(image.pixels[4:]), [0.5, 1, 2, 1])
            self.assertFalse(preflight.inspect_scene(self.scene, image).dirty_images)

    def test_overlay_handler_and_fallback(self):
        import gpu

        areas = bpy.context.screen.areas
        area = next(a for a in areas if a.type == "VIEW_3D")
        dock = next(a for a in areas if a.type == "DOPESHEET_EDITOR")
        self.addCleanup(setattr, dock, "type", dock.type)
        dock.type = "IMAGE_EDITOR"
        dock.spaces.active.mode = "VIEW"
        dock.spaces.active.use_image_pin = False
        previous = dock.spaces.active.image
        view = live_view.LiveView(area, "POST_VIEW_OVERLAY")
        try:
            view.open()
            self.assertIsNotNone(view.handle)
            view.display(rfvf.Frame(1, 2, 5, 0, 1, 1, 1, 1, 2, 2, 0, PAYLOAD))
            with bpy.context.temp_override(area=area), patch.object(
                    gpu.shader, "from_builtin", side_effect=RuntimeError("No GPU")) as shader:
                view._draw()
                shader.assert_called_once_with("IMAGE")
            view.check_overlay()
            self.assertIsNone(view.handle)
            self.assertEqual(view.fallback, "No GPU")
            self.assertEqual(dock.spaces.active.image, view.image)
        finally:
            view.close()
        self.assertEqual(dock.spaces.active.image, previous)

    def test_docked_view(self):
        area = next(a for a in bpy.context.screen.areas if a.type == "VIEW_3D")
        view = live_view.LiveView(area, "IMAGE_EDITOR")
        try:
            view._dock()
            view.display(rfvf.Frame(1, 2, 5, 0, 1, 1, 1, 1, 2, 2, 0, PAYLOAD))
            self.assertEqual(area.type, "VIEW_3D")
            self.assertEqual(view.editor.type, "IMAGE_EDITOR")
            self.assertEqual(view.editor.spaces.active.image, view.image)
        finally:
            view.close()

    def test_encoded_display(self):
        source = bpy.data.images.new("Source", 4, 4, alpha=True, float_buffer=True)
        self.addCleanup(bpy.data.images.remove, source)
        source.pixels[:] = [1.0, 0.1, 0.3, 1.0] * 16
        settings = self.scene.render.image_settings
        self.addCleanup(setattr, settings, "file_format", settings.file_format)
        with tempfile.TemporaryDirectory() as folder:
            for fmt, suffix, codec, flags in (("PNG", ".png", 4, 13), ("WEBP", ".webp", 1, 13),
                                              ("OPEN_EXR", ".exr", 3, 5)):
                settings.file_format = fmt
                path = Path(folder) / ("source" + suffix)
                source.save_render(str(path), scene=self.scene)
                frame = rfvf.Frame(1, codec, flags, 0, 1, 1, 2, 2, 4, 4, 0, path.read_bytes())
                self.view.display(frame)
                self.assertEqual(tuple(self.view.image.size), (4, 4))
                self.assertGreater(self.view.image.pixels[0], 0.1)
                self.assertEqual(self.view.image.use_view_as_render, fmt == "OPEN_EXR")

    def test_auto_connect_and_native_render_return(self):
        extension.register()
        self.addCleanup(extension.unregister)
        addon = bpy.context.preferences.addons.new()
        addon.module = extension.__name__
        self.addCleanup(bpy.context.preferences.addons.remove, addon)
        state = operators.runtime

        # Prepare a real 4x4 PNG payload for mock Companion downloads.
        sample = bpy.data.images.new("SamplePNG", 4, 4, alpha=True)
        self.addCleanup(bpy.data.images.remove, sample)
        sample.pixels[:] = [0.2, 0.8, 0.4, 1.0] * 16
        with tempfile.TemporaryDirectory() as folder:
            sample_path = Path(folder) / "sample.png"
            sample.save_render(str(sample_path), scene=self.scene)
            sample_bytes = sample_path.read_bytes()

            with Peer().serve(True, True) as peer:
                peer.sample_png_bytes = sample_bytes
                config = peer.discovery.parent / "rayflock/companion.json"
                config.parent.mkdir()
                config.write_bytes(peer.discovery.read_bytes())
                config.chmod(0o600)
                self.enterContext(patch.dict(os.environ, XDG_CONFIG_HOME=str(config.parents[1]),
                                             APPDATA=str(config.parents[1])))

                # 1. Auto-connect discovers Companion without manual button press.
                deadline = time.monotonic() + 3
                while not state.connected:
                    operators._auto_connect_tick()
                    peer.pump()
                    self.assertLess(time.monotonic(), deadline)
                    time.sleep(0.002)
                self.assertEqual((state.ready_workers, state.total_workers), (1, 1))
                self.assertIn("1 of 1 ready", state.fleet)

                # 2. Local fallback when scene.rayflock_use_cluster is disabled.
                self.scene.rayflock_use_cluster = False
                with patch.object(operators, "_invoke_native_render", return_value={"FINISHED"}) as native_render:
                    self.assertEqual(bpy.ops.rayflock.render_image(), {"FINISHED"})
                    native_render.assert_called_once_with(animation=False)
                self.scene.rayflock_use_cluster = True

                # 3. F12 Still render submits, tracks progress, downloads to scene filepath, and loads into Blender.
                self.addCleanup(setattr, self.scene.render, "engine", self.scene.render.engine)
                self.addCleanup(setattr, self.scene.render, "filepath", self.scene.render.filepath)
                self.scene.render.engine = "CYCLES"
                self.scene.render.image_settings.file_format = "PNG"
                out_prefix = str(Path(folder) / "still_out" / "shot_")
                self.scene.render.filepath = out_prefix
                self.scene.frame_set(1)
                self.assertEqual(bpy.ops.rayflock.render_image(), {"FINISHED"})
                deadline = time.monotonic() + 60
                while state.task is not None:
                    operators._tick()
                    peer.pump()
                    self.assertFalse(state.error, state.error)
                    self.assertLess(time.monotonic(), deadline)
                    time.sleep(0.005)
                expected_still = Path(bpy.path.abspath(self.scene.render.frame_path(frame=1)))
                self.assertTrue(expected_still.is_file(), f"missing returned still {expected_still}")
                self.assertEqual(state.last_output_path, str(expected_still))
                img = bpy.data.images.get("RayFlock Render")
                self.assertIsNotNone(img)
                self.assertEqual(tuple(img.size), (4, 4))

                # 4. Ctrl+F12 Animation render streams BOTH frames back to scene.render.frame_path.
                self.addCleanup(setattr, self.scene, "frame_start", self.scene.frame_start)
                self.addCleanup(setattr, self.scene, "frame_end", self.scene.frame_end)
                self.scene.frame_start = 1
                self.scene.frame_end = 2
                self.scene.render.filepath = str(Path(folder) / "anim_out" / "frame_")
                self.assertEqual(bpy.ops.rayflock.render_animation(), {"FINISHED"})
                deadline = time.monotonic() + 60
                while state.task is not None:
                    operators._tick()
                    peer.pump()
                    self.assertFalse(state.error, state.error)
                    self.assertLess(time.monotonic(), deadline)
                    time.sleep(0.005)
                for fnum in (1, 2):
                    fp = Path(bpy.path.abspath(self.scene.render.frame_path(frame=fnum)))
                    self.assertTrue(fp.is_file(), f"missing returned animation frame {fnum}: {fp}")
                dl_calls = [p for m, p, _ in peer.log if m == "POST" and p == "/jobs/j1/download"]
                self.assertGreaterEqual(len(dl_calls), 3)  # 1 still + 2 animation frames

    def test_rendered_shading_takeover_and_tiled_live(self):
        extension.register()
        self.addCleanup(extension.unregister)
        addon = bpy.context.preferences.addons.new()
        addon.module = extension.__name__
        self.addCleanup(bpy.context.preferences.addons.remove, addon)
        state = operators.runtime

        area = next(a for a in bpy.context.screen.areas if a.type == "VIEW_3D")
        orig_shading = area.spaces.active.shading.type
        self.addCleanup(setattr, area.spaces.active.shading, "type", orig_shading)
        self.addCleanup(setattr, self.scene.render, "engine", self.scene.render.engine)
        self.scene.render.engine = "CYCLES"
        self.scene.rayflock_use_cluster = True

        with Peer().serve(True, True) as peer:
            peer.enable_tiled_sessions = True
            config = peer.discovery.parent / "rayflock/companion.json"
            config.parent.mkdir()
            config.write_bytes(peer.discovery.read_bytes())
            config.chmod(0o600)
            self.enterContext(patch.dict(os.environ, XDG_CONFIG_HOME=str(config.parents[1]),
                                         APPDATA=str(config.parents[1])))

            # Switching 3D Viewport to RENDERED is intercepted -> flipped to SOLID + starts Tiled Live.
            area.spaces.active.shading.type = "RENDERED"
            self.assertTrue(operators.check_rendered_shading_takeover())
            self.assertEqual(area.spaces.active.shading.type, "SOLID")
            self.assertIsNotNone(state.live)
            self.assertTrue(state.live.hijacked_shading)
            self.assertTrue(state.live.follow)

            deadline = time.monotonic() + 60
            while state.live.view.completed_tiles < 2:
                operators._tick()
                peer.pump()
                self.assertFalse(state.error, state.error)
                self.assertLess(time.monotonic(), deadline)
                time.sleep(0.005)

            self.assertTrue(state.live.is_tiled)
            self.assertEqual((state.live.view.canvas_w, state.live.view.canvas_h), (8, 4))
            # Left half red (wrk-blackwell-sff), right half green (wrk-ryzen-395).
            self.assertAlmostEqual(float(state.live.view.canvas_buf[0, 0, 0]), 1.0, places=3)
            self.assertAlmostEqual(float(state.live.view.canvas_buf[0, 6, 1]), 1.0, places=3)
            self.assertEqual(len(state.live.view.active_tiles), 1)
            self.assertEqual(state.live.view.active_tiles[0]["color_hex"], "#f59e0b")

            # Switching shading to WIREFRAME exits hijacked Rendered session cleanly.
            area.spaces.active.shading.type = "WIREFRAME"
            deadline = time.monotonic() + 5
            while state.live is not None or state.task is not None:
                operators._tick()
                peer.pump()
                self.assertLess(time.monotonic(), deadline)
                time.sleep(0.002)
            self.assertEqual(peer.log[-1][1], "/sessions/s1/stop")


if __name__ == "__main__":
    print("Testing Blender", bpy.app.version_string, sys.version)
    suite = unittest.defaultTestLoader.loadTestsFromModule(sys.modules[__name__])
    result = unittest.TextTestRunner(verbosity=2).run(suite)
    if not result.wasSuccessful():
        raise RuntimeError("Extension tests failed")
