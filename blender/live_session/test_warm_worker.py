# SPDX-License-Identifier: GPL-3.0-or-later
"""Exercise the Go subprocess command envelope against a real headless Blender."""

import json
import os
from pathlib import Path
import shutil
import struct
import subprocess
import tempfile
import unittest


BLENDER = os.environ.get("BLENDER_EXE", "/Applications/Blender.app/Contents/MacOS/Blender")
WORKER = Path(__file__).resolve().with_name("warm_session_worker.py")


@unittest.skipUnless(shutil.which(BLENDER), "Set BLENDER_EXE to test the warm worker")
class WarmControl(unittest.TestCase):
    def test_negotiated_first_frame(self):
        commands = [
            {"type": "ping"},
            {"type": "apply_diff", "diff": {"session_id": "s", "epoch": 7, "rev": 1, "class": "HOT"}},
            {"type": "cancel", "epoch": 7, "rev": 1},
            {"type": "resync", "epoch": 8},
            {"type": "diff", "diff": {"session_id": "s", "epoch": 8, "rev": 2**40, "class": "HOT"}},
            {"type": "shutdown"},
        ]
        wire = "".join(json.dumps(cmd) + "\n" for cmd in commands).encode()
        codecs = ("WEBP_SDR8", "RGBA8_RAW", "RGBA16F_ZSTD", "PNG_SDR8")
        for code, name in enumerate(codecs, 1):
            with self.subTest(codec=name), tempfile.TemporaryDirectory() as folder:
                env = {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")}
                env.update(HOME=folder, TMPDIR=folder)
                session = {"session_id": "s", "engine": "CYCLES", "epoch": 7}
                # An unavailable backend must never be activated with an empty allowlist.
                spec = {"session": session, "sandbox_dir": folder, "samples": 1,
                        "device_backend": "OPTIX", "gpu_uuids": []}
                settings = session if code % 2 else spec
                settings.update(codec=name, resolution_x=72, resolution_y=56)
                path = Path(folder) / "spec.json"
                path.write_text(json.dumps(spec))
                args = [BLENDER, "--background", "--factory-startup", "--disable-autoexec",
                        "--python-exit-code", "1", "--python", str(WORKER), "--", "--spec", str(path)]
                binary_stdout = code == 4
                if binary_stdout:
                    args.extend(["--frame-mode", "stdout"])
                proc = subprocess.run(args, env=env, input=wire, capture_output=True, timeout=90)
                log = proc.stderr if binary_stdout else proc.stdout
                self.assertEqual(proc.returncode, 0, log)
                events = [json.loads(line) for line in log.splitlines() if line.startswith(b"{")]
                self.assertEqual([e["type"] for e in events],
                                 ["ready", "pong", "canceled", "resync_started",
                                  "resync_done", "ack_rev", "closed"], log)
                ready = events[0]
                self.assertEqual((ready["resolution_x"], ready["resolution_y"],
                                  ready["codec"], ready["codec_name"]), (72, 56, code, name))
                raw = proc.stdout if binary_stdout else (Path(folder) / "frames.rfvf").read_bytes()
                size, magic, version, codec, epoch, rev, width, height = struct.unpack_from(
                    ">I4sBB2xIQ8xHH", raw)
                self.assertEqual((size, magic, version, codec, epoch, rev, width, height),
                                 (len(raw) - 4, b"RFVF", 1, code, 8, 2**40, 72, 56))

    def test_tiled_rfvt_and_overscan(self):
        # Exercise two sequential work-stealing tiles for the SAME (epoch, rev)
        # with overscan guard band cropping and 52-byte RFVT binary framing.
        tile0 = {"tile_id": 0, "total_tiles": 4, "x": 0, "y": 0, "width": 64, "height": 48,
                 "canvas_w": 128, "canvas_h": 96, "overscan_px": 16, "worker_slot": 2}
        tile1 = {"tile_id": 1, "total_tiles": 4, "x": 64, "y": 0, "width": 64, "height": 48,
                 "canvas_w": 128, "canvas_h": 96, "overscan_px": 16, "worker_slot": 2}
        commands = [
            {"type": "diff", "diff": {"session_id": "st", "epoch": 1, "rev": 3, "class": "HOT", "tile": tile0}},
            {"type": "diff", "diff": {"session_id": "st", "epoch": 1, "rev": 3, "class": "HOT", "tile": tile1}},
            {"type": "shutdown"},
        ]
        wire = "".join(json.dumps(cmd) + "\n" for cmd in commands).encode()
        for codec_id, codec_name in ((4, "PNG_SDR8"), (2, "RGBA8_RAW")):
            with self.subTest(codec=codec_name), tempfile.TemporaryDirectory() as folder:
                env = {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")}
                env.update(HOME=folder, TMPDIR=folder)
                spec = {
                    "session": {"session_id": "st", "engine": "CYCLES", "epoch": 1,
                                "codec": codec_name, "resolution_x": 128, "resolution_y": 96},
                    "sandbox_dir": folder, "samples": 1, "device_backend": "CPU", "gpu_uuids": [],
                }
                path = Path(folder) / "spec.json"
                path.write_text(json.dumps(spec))
                args = [BLENDER, "--background", "--factory-startup", "--disable-autoexec",
                        "--python-exit-code", "1", "--python", str(WORKER), "--", "--spec", str(path)]
                proc = subprocess.run(args, env=env, input=wire, capture_output=True, timeout=90)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                events = [json.loads(line) for line in proc.stdout.splitlines() if line.startswith(b"{")]
                acks = [e for e in events if e["type"] == "ack_rev"]
                self.assertEqual([a.get("tile_id") for a in acks], [0, 1], events)

                raw = (Path(folder) / "frames.rfvf").read_bytes()
                pos = 0
                decoded = []
                while pos < len(raw):
                    (flen,) = struct.unpack_from(">I", raw, pos)
                    frame = raw[pos + 4:pos + 4 + flen]
                    pos += 4 + flen
                    hdr = struct.unpack_from(">4sBBBBIQIIHHIHHHHHHBBBB", frame)
                    decoded.append((hdr, frame[52:]))
                self.assertEqual(len(decoded), 2)
                for idx, (hdr, payload) in enumerate(decoded):
                    magic, ver, cid, _flags, _res, epoch, rev, _sd, _st, w, h, _ms, tid, total, tx, ty, cw, ch, slot, *_ = hdr
                    self.assertEqual((magic, ver, cid, epoch, rev, w, h, tid, total, tx, ty, cw, ch, slot),
                                     (b"RFVT", 1, codec_id, 1, 3, 64, 48, idx, 4, idx * 64, 0, 128, 96, 2))
                    if codec_id == 2:
                        self.assertEqual(len(payload), 64 * 48 * 4)
                    else:
                        self.assertTrue(payload.startswith(b"\x89PNG"))

    def test_progressive_rfvt_sample_waves(self):
        tile0 = {"tile_id": 0, "total_tiles": 4, "x": 0, "y": 0, "width": 64, "height": 48,
                 "canvas_w": 128, "canvas_h": 96, "overscan_px": 0, "worker_slot": 1}
        commands = [
            {"type": "diff", "diff": {"session_id": "sp", "epoch": 1, "rev": 1, "class": "HOT",
                                      "samples": 8, "progressive": True, "tile": tile0}},
            {"type": "shutdown"},
        ]
        wire = "".join(json.dumps(cmd) + "\n" for cmd in commands).encode()
        with tempfile.TemporaryDirectory() as folder:
            env = {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")}
            env.update(HOME=folder, TMPDIR=folder)
            spec = {
                "session": {"session_id": "sp", "engine": "CYCLES", "epoch": 1,
                            "codec": "PNG_SDR8", "resolution_x": 128, "resolution_y": 96},
                "sandbox_dir": folder, "samples": 8, "device_backend": "CPU", "gpu_uuids": [],
            }
            path = Path(folder) / "spec.json"
            path.write_text(json.dumps(spec))
            args = [BLENDER, "--background", "--factory-startup", "--disable-autoexec",
                    "--python-exit-code", "1", "--python", str(WORKER), "--", "--spec", str(path)]
            proc = subprocess.run(args, env=env, input=wire, capture_output=True, timeout=90)
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            raw = (Path(folder) / "frames.rfvf").read_bytes()
            pos = 0
            waves = []
            while pos < len(raw):
                (flen,) = struct.unpack_from(">I", raw, pos)
                frame = raw[pos + 4:pos + 4 + flen]
                pos += 4 + flen
                hdr = struct.unpack_from(">4sBBBBIQIIHHIHHHHHHBBBB", frame)
                magic, _ver, _cid, flags, _res, _ep, _rev, sd, st, w, h, *_ = hdr
                self.assertEqual((magic, w, h, st), (b"RFVT", 64, 48, 8))
                waves.append((sd, bool(flags & 1)))
            # 8 samples -> waves 1, 2, 4, 8 (only last has FrameFlagFinal set!)
            self.assertEqual(waves, [(1, False), (2, False), (4, False), (8, True)])

    def test_progressive_not_preempted_by_ping_or_same_rev_tile(self):
        tile0 = {"tile_id": 0, "total_tiles": 4, "x": 0, "y": 0, "width": 64, "height": 48,
                 "canvas_w": 128, "canvas_h": 96, "overscan_px": 0, "worker_slot": 1}
        tile1 = {"tile_id": 1, "total_tiles": 4, "x": 64, "y": 0, "width": 64, "height": 48,
                 "canvas_w": 128, "canvas_h": 96, "overscan_px": 0, "worker_slot": 1}
        commands = [
            {"type": "diff", "diff": {"session_id": "sp2", "epoch": 1, "rev": 2, "class": "HOT",
                                      "samples": 4, "progressive": True, "tile": tile0}},
            {"type": "ping"},
            {"type": "diff", "diff": {"session_id": "sp2", "epoch": 1, "rev": 2, "class": "HOT",
                                      "samples": 4, "progressive": True, "tile": tile1}},
            {"type": "shutdown"},
        ]
        wire = "".join(json.dumps(cmd) + "\n" for cmd in commands).encode()
        with tempfile.TemporaryDirectory() as folder:
            env = {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")}
            env.update(HOME=folder, TMPDIR=folder)
            spec = {
                "session": {"session_id": "sp2", "engine": "CYCLES", "epoch": 1,
                            "codec": "PNG_SDR8", "resolution_x": 128, "resolution_y": 96},
                "sandbox_dir": folder, "samples": 4, "device_backend": "CPU", "gpu_uuids": [],
            }
            path = Path(folder) / "spec.json"
            path.write_text(json.dumps(spec))
            args = [BLENDER, "--background", "--factory-startup", "--disable-autoexec",
                    "--python-exit-code", "1", "--python", str(WORKER), "--", "--spec", str(path)]
            proc = subprocess.run(args, env=env, input=wire, capture_output=True, timeout=90)
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            events = [json.loads(line) for line in proc.stdout.splitlines() if line.startswith(b"{")]
            self.assertTrue(any(e["type"] == "pong" for e in events), events)
            acks = [e.get("tile_id") for e in events if e["type"] == "ack_rev"]
            self.assertEqual(acks, [0, 1], events)


if __name__ == "__main__":
    unittest.main()
