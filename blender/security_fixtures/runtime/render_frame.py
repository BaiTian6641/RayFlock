# SPDX-License-Identifier: GPL-3.0-or-later
"""Security test harness render script matching SubprocessBlenderExecutor's
`--spec <path> --result <path>` CLI invocation.

Intentionally renders the .blend ALREADY loaded via Blender's CLI flags
(without re-opening via open_mainfile(use_scripts=False)) so the test directly
verifies that SubprocessBlenderExecutor's `--factory-startup --disable-autoexec`
CLI flags block BOTH embedded Text `use_module=True` scripts AND scripted Drivers
during depsgraph evaluation and full Cycles frame rendering.
"""

import argparse
import json
from pathlib import Path
import sys
import time

import bpy


def parse_args():
    argv = sys.argv[sys.argv.index("--") + 1:] if "--" in sys.argv else []
    parser = argparse.ArgumentParser()
    parser.add_argument("--spec", required=True)
    parser.add_argument("--result", required=True)
    return parser.parse_args(argv)


def main():
    args = parse_args()
    start = time.perf_counter()

    with open(args.spec, "r", encoding="utf-8") as fh:
        spec = json.load(fh)

    scene = bpy.context.scene
    scene.render.engine = "CYCLES"
    scene.cycles.device = "CPU"
    scene.cycles.samples = 1
    scene.cycles.use_denoising = False
    scene.render.resolution_x = 32
    scene.render.resolution_y = 32
    scene.render.resolution_percentage = 100
    scene.render.image_settings.file_format = "PNG"

    # Force frame stepping + full depsgraph evaluation so any enabled scripted Driver executes.
    frame = int(spec.get("task", {}).get("frame_num", 1) or 1)
    scene.frame_set(frame)
    depsgraph = bpy.context.evaluated_depsgraph_get()
    depsgraph.update()
    for obj in scene.objects:
        _ = obj.evaluated_get(depsgraph).location.x

    out_dir = Path(spec.get("output_dir") or Path(args.result).parent).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    out_png = out_dir / f"frame_{frame:04d}.png"
    scene.render.filepath = str(out_png)
    scene.render.use_file_extension = False

    bpy.ops.render.render(scene=scene.name, write_still=True)

    duration_ms = max(1, int((time.perf_counter() - start) * 1000))
    result = {
        "output_path": str(out_png),
        "peak_vram_mb": 0,
        "duration_ms": duration_ms,
        "samples_per_sec": 1000.0 / float(duration_ms),
    }
    Path(args.result).write_text(json.dumps(result), encoding="utf-8")
    print("RAYFLOCK_RESULT:" + json.dumps(result), flush=True)


if __name__ == "__main__":
    main()
