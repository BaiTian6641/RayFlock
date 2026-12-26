# SPDX-License-Identifier: GPL-3.0-or-later
"""Run with python3 -B blender/tests/test_stream_e.py --device CPU -v.

The host test runner only needs the standard library. Pixel checks run under
Blender 5.3.1 with the NumPy, OpenImageIO and Zstandard libraries shipped with it.
"""

import argparse
import json
import os
from pathlib import Path
import queue
import shutil
import struct
import subprocess
import sys
import tempfile
import threading
import unittest

ROOT = Path(__file__).resolve().parents[1]
BLENDER = os.environ.get("BLENDER_EXE", "/Applications/Blender.app/Contents/MacOS/Blender")
DEVICE = "CPU"


def command(script, *args):
    return [BLENDER, "--background", "--factory-startup", "--disable-autoexec",
            "--python-exit-code", "1", "--python", str(ROOT / script), "--", *map(str, args)]


@unittest.skipUnless(shutil.which(BLENDER), "set BLENDER_EXE to Blender 5.3.1")
class StreamE(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(dir=ROOT / "tests")
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")}
        self.env.update(HOME=str(self.root), TMPDIR=str(self.root))
        if sys.platform.startswith("linux"):
            self.env.pop("DISPLAY", None)
            self.env.pop("WAYLAND_DISPLAY", None)
            self.env["VK_LOADER_DRIVERS_DISABLE"] = "*lavapipe*,*lvp*,*swrast*"

    def spec_file(self, **spec):
        path = self.root / "spec.json"
        path.write_text(json.dumps({"output_dir": self.root, **spec}, default=str), encoding="utf-8")
        return path

    def run_script(self, script, *args, status=0, stdin=None):
        result = subprocess.run(command(script, *args), env=self.env, input=stdin, timeout=120,
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        self.assertEqual(result.returncode, status, result.stdout)
        return result.stdout

    def job(self, script, prefix="RESULT", **spec):
        log = self.run_script(script, self.spec_file(**spec), "--device", DEVICE)
        marker = f"RAYFLOCK_{prefix}_JSON:"
        messages = [json.loads(line[len(marker):]) for line in log.splitlines() if line.startswith(marker)]
        self.assertEqual(len(messages), 1, log)
        self.assertTrue(messages[0]["ok"], log)
        return messages[0]

    def check(self, operation):
        log = self.run_script("tests/scene_checks.py", operation, self.root)
        self.assertIn("CHECK_OK", log)
        for line in log.splitlines():
            if line.startswith("PIXEL_METRICS:"):
                print(line, flush=True)

    def test_probe(self):
        log = self.run_script("runtime/probe_node.py", self.root, "--device", DEVICE)
        result = json.loads(log.split("RAYFLOCK_PROBE_JSON:")[1].splitlines()[0])
        self.assertTrue(result["ok"])
        runtime = result["blender_runtimes"][0]
        self.assertTrue(runtime["has_openimageio"] and runtime["has_replay_engine"])
        self.assertTrue(runtime["supports_sample_subset"])
        self.assertIn(DEVICE, runtime["supported_backends"])
        self.assertTrue(result["verified"]["cycles_verified"])
        self.assertIsInstance(result["verified"]["eevee_verified"], bool)

    def test_probe_rejects_unavailable_gpu(self):
        log = self.run_script("runtime/probe_node.py", self.root, "--device", "OPTIX",
                              "--gpu-uuids", "GPU-definitely-not-present", status=1)
        report = json.loads(log.split("RAYFLOCK_PROBE_JSON:")[1].splitlines()[0])
        self.assertFalse(report["ok"])
        self.assertFalse(report["verified"]["cycles_verified"])
        self.assertFalse(any(g["enabled"] for g in report["gpu_devices"]))

    def test_full_frame_file_outputs(self):
        self.check("setup")
        result = self.job("runtime/render_frame.py", blend_path=self.root / "fixture.blend",
                          task={"kind": "RENDER_FRAME", "frame_num": 1},
                          total_samples=2, cpu_thread_limit=2, output_format="PNG")
        outputs = self.root / "file_outputs"
        paths = [Path(p) for p in result["file_output_paths"]]
        self.assertTrue(paths, result)
        self.assertEqual(paths, sorted(p for p in outputs.rglob("*") if p.is_file()))
        for path in paths:
            self.assertTrue(path.is_relative_to(outputs))
            self.assertFalse(path.is_symlink())
            self.assertGreater(path.stat().st_size, 0)
        self.assertTrue(Path(result["output_path"]).is_file())

    def test_pipeline(self):
        self.check("setup")
        common = {"blend_path": self.root / "fixture.blend", "cpu_thread_limit": 2,
                  "job": {"engine": "CYCLES", "total_samples": 96,
                          "spec": {"output_format": "PNG", "denoise_policy": "PRESERVE_SCENE"}}}
        slices = []
        for start, count in ((0, 32), (32, 64)):
            task = dict(frame_num=1, sample_start=start, sample_count=count, seed=4267)
            result = self.job("runtime/render_slice.py", task=task, **common)
            self.assertEqual(len(result["passes"]), 8)
            self.assertEqual(result["total_samples"], 96)
            slices.append(dict(exr_path=result["output_path"], sample_start=start, sample_count=count))
        merged = self.job("finalizer/merge_exr_oiio.py", "MERGE", slices=slices, **common)
        self.assertEqual(merged["subimages"], result["passes"])
        final_spec = dict(merged_exr_path=merged["merged_exr_path"], **common)
        result = self.job("finalizer/replay_finalize.py", "FINALIZE", **final_spec)
        self.assertEqual(result["finalizer_method"], "REPLAY_ENGINE", result)
        self.assertEqual(len(result["file_output_paths"]), 1, result)
        self.assertTrue(Path(result["file_output_paths"][0]).is_relative_to(self.root / "file_outputs"))
        self.job("finalizer/replay_finalize.py", "FINALIZE", **final_spec,
                 finalizer_method="COMPOSITOR_IMAGE", output_path=self.root / "fallback.png",
                 sandbox_output_dir=self.root / "fallback")
        self.check("verify")
        self.job("finalizer/replay_finalize.py", "FINALIZE", **final_spec,
                 denoise_policy="UNIFIED_OIDN", output_path=self.root / "oidn.png")
        self.assertGreater((self.root / "oidn.png").stat().st_size, 100)
        self.job("finalizer/replay_finalize.py", "FINALIZE", **final_spec, denoise_policy="RAW_ONLY",
                 output_format="OPEN_EXR_MULTILAYER", output_path=self.root / "raw.exr")
        self.assertEqual((self.root / "raw.exr").read_bytes(), Path(merged["merged_exr_path"]).read_bytes())

    def test_pass_rules(self):
        self.check("synthetic")

    def test_adapters_and_patches(self):
        self.check("adapters")

    def test_preview_frame_and_scout(self):
        spec = dict(resolution_x=80, resolution_y=48, total_samples=4, seed=100, denoise=False)
        preview = self.root / "preview.webp"
        result = self.job("runtime/render_slice.py", **spec, sample_offset=0, sample_subset_length=4,
                          preview_interval_samples=2, preview_path=preview)
        self.assertEqual(preview.read_bytes()[8:12], b"WEBP")
        self.assertTrue(Path(result["output_path"]).exists())
        for kind in ("SCOUT_FRAME", "RENDER_FRAME"):
            result = self.job("runtime/render_frame.py", **spec, kind=kind, engine="CYCLES")
            self.assertGreater(result["peak_memory_mb"], 0)
            self.assertGreaterEqual(result["peak_vram_mb"], 0)
            self.assertEqual(result["scout"], kind == "SCOUT_FRAME")
            self.assertTrue(Path(result["output_path"]).read_bytes().startswith(b"\x89PNG"))

    def warm_config(self, codec):
        return self.spec_file(session={"session_id": "live", "engine": "CYCLES", "epoch": 7},
                              frame_path=self.root / "frames.bin", codec=codec,
                              resolution_x=96, resolution_y=72, samples=2)

    def frames(self, codec, revisions):
        payloads = []
        with (self.root / "frames.bin").open("rb") as stream:
            for epoch, rev in revisions:
                size, = struct.unpack(">I", stream.read(4))
                header = struct.unpack(">4sBBBBIQIIHHI", stream.read(36))
                flags = 13 if codec in (1, 4) else 5
                self.assertEqual(header[:-1], (b"RFVF", 1, codec, flags, 0, epoch, rev, 2, 2, 96, 72))
                self.assertGreater(header[-1], 0)
                self.assertGreater(size, 36)
                data = stream.read(size - 36)
                self.assertEqual(len(data), size - 36)
                payloads.append(data)
            self.assertEqual(stream.read(), b"")
        return payloads

    def test_warm_session(self):
        args = command("live_session/warm_session_worker.py", self.warm_config("WebP_SDR8"),
                       "--device", DEVICE)
        with subprocess.Popen(args, env=self.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT, text=True) as process:
            lines = queue.Queue()

            def collect():
                for line in process.stdout:
                    lines.put(line)
                lines.put(None)

            reader = threading.Thread(target=collect, daemon=True)
            reader.start()

            def expect(kind, **cmd):
                if cmd:
                    process.stdin.write(json.dumps(cmd) + "\n")
                    process.stdin.flush()
                log = []
                while True:
                    line = lines.get(timeout=60)
                    self.assertIsNotNone(line, "".join(log))
                    log.append(line)
                    if line.startswith("{"):
                        event = json.loads(line)
                        self.assertEqual(event["type"], kind, "".join(log))
                        return event

            try:
                expect("ready")
                expect("pong", cmd="ping")
                base = 2**40
                for i in range(1, 4):
                    diff = dict(epoch=7, rev=base+i, session_id="live", camera=dict(lens_mm=30+10*i),
                                lights=[dict(name="Light", energy=300*i)], **{"class": "HOT"})
                    ack = expect("ack_rev", cmd="apply_diff", diff=diff)
                    self.assertEqual(ack["rev"], base+i)
                    self.assertIn(ack["readback"], ("save_render", "viewer"))
                dropped = expect("dropped", cmd="apply_diff", epoch=7, rev=base+1)
                self.assertEqual(dropped["reason"], "stale")
                expect("error", cmd="apply_diff", rev=base+4, python="raise RuntimeError()")
                expect("closed", cmd="shutdown")
                self.assertEqual(process.wait(timeout=20), 0)
                reader.join(timeout=5)
            finally:
                if process.poll() is None:
                    process.kill()
        payloads = self.frames(1, [(7, base+i) for i in range(1, 4)])
        self.assertEqual(len(set(payloads)), 3)
        for data in payloads:
            self.assertEqual(data[:4], b"RIFF")
            self.assertEqual(data[8:12], b"WEBP")

    def test_coalescing_and_other_codecs(self):
        commands = [
            dict(cmd="apply_diff", rev=1, camera=dict(follow_view3d=True, lens_mm=60)),
            dict(cmd="apply_diff", rev=2, world=dict(strength=0.5)),
            dict(cmd="cancel", rev=2), dict(cmd="resync", epoch=8),
            dict(cmd="apply_diff", epoch=7, rev=99),
            dict(cmd="apply_diff", epoch=8, rev=1, objects=[dict(name="Cube", hide_render=False)]),
            dict(cmd="apply_diff", epoch=8, rev=2, camera=dict(is_ortho=True, ortho_scale=6, shift_x=0.2)),
            dict(cmd="shutdown"),
        ]
        for codec in (2, 3, 4):
            with self.subTest(codec=codec):
                log = self.run_script("live_session/warm_session_worker.py", self.warm_config(codec),
                                      "--device", DEVICE, stdin="".join(json.dumps(c)+"\n" for c in commands))
                events = [json.loads(line) for line in log.splitlines() if line.startswith("{")]
                self.assertNotIn("error", [e["type"] for e in events], log)
                self.assertIn("canceled", [e["type"] for e in events], log)
                self.assertEqual([e["reason"] for e in events if e["type"] == "dropped"],
                                 ["superseded", "stale", "superseded"], log)
                payload, = self.frames(codec, [(8, 2)])
                if codec == 2:
                    self.assertEqual(len(payload), 96*72*4)
                elif codec == 3:
                    self.assertEqual(payload[:4], b"\x28\xb5\x2f\xfd")
                else:
                    self.assertEqual(payload[:8], b"\x89PNG\r\n\x1a\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(add_help=False)
    parser.add_argument("--device", default="CPU")
    options, rest = parser.parse_known_args()
    DEVICE = options.device.upper()
    unittest.main(argv=[sys.argv[0], *rest])
