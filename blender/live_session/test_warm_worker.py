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


if __name__ == "__main__":
    unittest.main()
