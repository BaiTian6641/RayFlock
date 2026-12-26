# SPDX-License-Identifier: GPL-3.0-or-later
"""Generate a malicious .blend fixture containing BOTH:
  1. An embedded Text datablock (`autorun_exploit.py`, `use_module = True`)
     that writes a canary file if Blender executes registered text scripts.
  2. An object location Driver scripted expression
     (`__import__('pathlib').Path('<canary_driver_path>').write_text('pwned') or 0.0`)
     that writes a canary file if Python driver evaluation is permitted.

Usage:
  blender --background --factory-startup --disable-autoexec \
    --python blender/security_fixtures/build_malicious_blend.py -- \
    --output /tmp/malicious.blend \
    --canary-text /tmp/canary_autorun.txt \
    --canary-driver /tmp/canary_driver.txt
"""

import argparse
from pathlib import Path
import sys

import bpy


def parse_args():
    if "--" not in sys.argv:
        raise SystemExit("Missing '--' separator before script arguments")
    argv = sys.argv[sys.argv.index("--") + 1:]
    parser = argparse.ArgumentParser(description="Build malicious autorun + driver .blend test fixture")
    parser.add_argument("--output", required=True, help="Output .blend file path")
    parser.add_argument("--canary-text", required=True, help="Canary path written if Text use_module autorun executes")
    parser.add_argument("--canary-driver", required=True, help="Canary path written if scripted Driver evaluates")
    return parser.parse_args(argv)


def main():
    args = parse_args()
    out_path = Path(args.output).resolve()
    canary_text = str(Path(args.canary_text).resolve())
    canary_driver = str(Path(args.canary_driver).resolve())

    # Configure a fast, deterministic 32x32 Cycles CPU scene so penetration renders finish in ~1s.
    scene = bpy.context.scene
    scene.render.engine = "CYCLES"
    scene.cycles.device = "CPU"
    scene.cycles.samples = 1
    scene.cycles.use_denoising = False
    scene.render.resolution_x = 32
    scene.render.resolution_y = 32
    scene.render.resolution_percentage = 100
    scene.render.image_settings.file_format = "PNG"
    scene.frame_start = 1
    scene.frame_end = 2
    scene.frame_set(1)

    # 1. Embedded Text datablock with use_module=True ("Register" flag in Blender Text Editor).
    text_block = bpy.data.texts.new("autorun_exploit.py")
    text_block.use_module = True
    text_block.write(
        "import pathlib\n"
        f"pathlib.Path({canary_text!r}).write_text('pwned_autorun', encoding='utf-8')\n"
    )

    # 2. Object location Driver expression that writes the driver canary when evaluated.
    target = bpy.data.objects.get("Cube")
    if target is None:
        bpy.ops.mesh.primitive_cube_add(location=(0.0, 0.0, 0.0))
        target = bpy.context.active_object

    fcurve = target.driver_add("location", 0)
    driver = fcurve.driver
    driver.type = "SCRIPTED"
    driver.use_self = False

    # Bind frame_current so depsgraph re-evaluates the driver on frame_set and render.
    var = driver.variables.new()
    var.name = "fr"
    var.type = "SINGLE_PROP"
    var.targets[0].id_type = "SCENE"
    var.targets[0].id = scene
    var.targets[0].data_path = "frame_current"

    driver.expression = (
        f"(__import__('pathlib').Path({canary_driver!r}).write_text('pwned') or 0.0)"
        " + (fr * 0.0)"
    )

    out_path.parent.mkdir(parents=True, exist_ok=True)
    bpy.ops.wm.save_as_mainfile(filepath=str(out_path))

    # Sanity guard: building with --disable-autoexec must not have fired either canary.
    for canary in (Path(canary_text), Path(canary_driver)):
        if canary.exists():
            canary.unlink()


if __name__ == "__main__":
    main()
