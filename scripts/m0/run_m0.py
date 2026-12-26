#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""RayFlock M0 Empirical Verification Runner.

Orchestrates E03/E04, E06/E07, E08/E09, and E11 against a local Blender executable
and writes a consolidated JSON summary.
"""
import argparse
import json
import os
import subprocess
import sys
import tempfile


def run_blender_script(blender_bin, script_path, args, marker):
    cmd = [
        blender_bin,
        "--background",
        "--factory-startup",
        "--disable-autoexec",
        "--python",
        script_path,
        "--",
        *args,
    ]
    env = os.environ.copy()
    for var in ("PYTHONPATH", "PYTHONHOME", "PYTHONSTARTUP", "BLENDER_USER_SCRIPTS"):
        env.pop(var, None)
    proc = subprocess.run(cmd, capture_output=True, text=True, env=env, timeout=300)
    parsed = None
    for line in proc.stdout.splitlines():
        if line.startswith(marker):
            parsed = json.loads(line[len(marker) :])
    return {
        "returncode": proc.returncode,
        "result": parsed,
        "stderr_tail": proc.stderr[-1000:] if proc.stderr else "",
        "stdout_tail": proc.stdout[-1000:] if parsed is None else "",
    }


def main():
    parser = argparse.ArgumentParser(description="Run RayFlock M0 Blender 5.3.1 empirical checks")
    parser.add_argument(
        "--blender",
        default="/Applications/Blender.app/Contents/MacOS/Blender",
        help="Path to Blender binary",
    )
    parser.add_argument("--device", default="METAL", help="Preferred Cycles backend (METAL/OPTIX/CUDA/CPU)")
    parser.add_argument("--out-json", default="", help="Optional path to save consolidated JSON report")
    args = parser.parse_args()

    repo_root = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
    with tempfile.TemporaryDirectory(prefix="rayflock_m0_") as tmp:
        results = {}
        tests = [
            ("e03_sample_subset", os.path.join(repo_root, "blender/m0/e03_sample_subset.py"), [os.path.join(tmp, "e03"), args.device], "M0_E03_JSON:"),
            ("e06_warm_viewer", os.path.join(repo_root, "blender/m0/e06_warm_viewer.py"), [os.path.join(tmp, "e06"), args.device], "M0_E06_JSON:"),
            ("e08_replay_engine", os.path.join(repo_root, "blender/m0/e08_replay_engine.py"), [os.path.join(tmp, "e08")], "M0_E08_JSON:"),
            ("e11_asset_closure", os.path.join(repo_root, "blender/m0/e11_asset_closure.py"), [os.path.join(tmp, "e11")], "M0_E11_JSON:"),
        ]
        all_ok = True
        for name, script, sargs, marker in tests:
            print(f"=== Running {name} ===", flush=True)
            res = run_blender_script(args.blender, script, sargs, marker)
            results[name] = res
            if res["returncode"] != 0 or res["result"] is None:
                all_ok = False
                print(f"[FAIL] {name} rc={res['returncode']}\n{res['stderr_tail']}\n{res['stdout_tail']}", file=sys.stderr)
            else:
                print(f"[OK] {name}: {json.dumps(res['result'])}", flush=True)

        summary = {"blender": args.blender, "device": args.device, "all_executed": all_ok, "experiments": results}
        if args.out_json:
            with open(args.out_json, "w", encoding="utf-8") as f:
                json.dump(summary, f, indent=2)
        if not all_ok:
            sys.exit(1)


if __name__ == "__main__":
    main()
