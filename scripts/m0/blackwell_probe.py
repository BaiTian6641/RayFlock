#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""RayFlock Standalone Blackwell Workstation Hardware & Blender Readiness Probe (E10).

Zero-dependency standalone script for Windows 11 and Linux workstations equipped with
NVIDIA RTX PRO 4000 Blackwell SFF (sm_120, 24 GB GDDR7 ECC, 70W TDP, Vulkan 1.4).

Usage:
    python3 blackwell_probe.py [--blender /path/to/blender] [--json-out probe.json]
"""
import argparse
import json
import os
import platform
import re
import shutil
import subprocess
import sys
import tempfile
import time


def probe_nvidia_smi():
    smi = shutil.which("nvidia-smi")
    if not smi:
        return {"available": False, "error": "nvidia-smi not found in PATH"}
    fields = [
        "name",
        "uuid",
        "driver_version",
        "memory.total",
        "memory.free",
        "power.draw",
        "power.limit",
        "clocks_event_reasons.sw_power_cap",
        "clocks_event_reasons.hw_thermal_slowdown",
        "ecc.errors.uncorrected.aggregate.total",
        "temperature.gpu",
    ]
    cmd = [smi, f"--query-gpu={','.join(fields)}", "--format=csv,noheader,nounits"]
    proc = subprocess.run(cmd, capture_output=True, text=True, timeout=15)
    if proc.returncode != 0:
        # Fallback to minimal query for drivers with older field names
        min_fields = ["name", "uuid", "driver_version", "memory.total", "power.limit", "temperature.gpu"]
        proc = subprocess.run(
            [smi, f"--query-gpu={','.join(min_fields)}", "--format=csv,noheader,nounits"],
            capture_output=True,
            text=True,
            timeout=15,
        )
        fields = min_fields
        if proc.returncode != 0:
            return {"available": False, "error": proc.stderr.strip() or proc.stdout.strip()}

    gpus = []
    for line in proc.stdout.strip().splitlines():
        parts = [p.strip() for p in line.split(",")]
        row = dict(zip(fields, parts))
        driver = row.get("driver_version", "")
        major = 0
        m = re.match(r"^(\d+)", driver)
        if m:
            major = int(m.group(1))
        ecc_raw = row.get("ecc.errors.uncorrected.aggregate.total", "N/A")
        ecc_uncorrected = int(ecc_raw) if ecc_raw.isdigit() else 0
        sw_power_cap = str(row.get("clocks_event_reasons.sw_power_cap", "")).lower() == "active"
        hw_thermal = str(row.get("clocks_event_reasons.hw_thermal_slowdown", "")).lower() == "active"

        advisories = []
        if major < 570:
            advisories.append(f"FAIL: Driver {driver} < R570 (Blackwell requires R570+, Blender 5.3.1 CUDA 13 requires R580+)")
        elif major < 580:
            advisories.append(f"WARN: Driver {driver} < R580 (OK for 4.5/5.2; upgrade to R580+ for Blender 5.3.1 CUDA 13)")
        else:
            advisories.append(f"OK: Driver {driver} satisfies R580+ CUDA 13 / Blackwell gate")
        if sw_power_cap:
            advisories.append("INFO: SwPowerCap active — healthy normal envelope for 70W RTX PRO 4000 Blackwell SFF")
        if hw_thermal:
            advisories.append("WARN: HwThermalSlowdown active — inspect workstation airflow")
        if ecc_uncorrected > 0:
            advisories.append(f"FAIL: Uncorrected ECC errors detected ({ecc_uncorrected}) — GPU requires hardware check")

        gpus.append(
            {
                "raw": row,
                "driver_major": major,
                "is_blackwell": "blackwell" in row.get("name", "").lower() or "rtx 50" in row.get("name", "").lower(),
                "ecc_uncorrected": ecc_uncorrected,
                "sw_power_cap_healthy_envelope": sw_power_cap,
                "hw_thermal_slowdown": hw_thermal,
                "advisories": advisories,
            }
        )
    return {"available": True, "gpus": gpus}


def probe_windows_session():
    if platform.system() != "Windows":
        return {"applicable": False}
    info = {"applicable": True, "session_id": None, "tdr_delay": None, "advisories": []}
    try:
        import ctypes

        pid = os.getpid()
        sid = ctypes.c_uint32(0)
        if ctypes.windll.kernel32.ProcessIdToSessionId(pid, ctypes.byref(sid)):
            info["session_id"] = int(sid.value)
            if sid.value == 0:
                info["advisories"].append("WARN: Running in Windows Session 0 — EEVEE/Vulkan masked; use User-Session Tray Agent for full EEVEE.")
            else:
                info["advisories"].append(f"OK: Interactive User Session {sid.value} (Cycles + EEVEE Vulkan supported)")
    except Exception as ex:
        info["advisories"].append(f"WARN: Could not inspect Windows session: {ex}")
    try:
        import winreg

        key = winreg.OpenKey(winreg.HKEY_LOCAL_MACHINE, r"SYSTEM\CurrentControlSet\Control\GraphicsDrivers")
        val, _ = winreg.QueryValueEx(key, "TdrDelay")
        info["tdr_delay"] = int(val)
        if int(val) < 10:
            info["advisories"].append(f"INFO: WDDM TdrDelay={val}s; consider 30s for heavy Cycles/OptiX scenes.")
    except FileNotFoundError:
        info["tdr_delay"] = 2
        info["advisories"].append("INFO: WDDM TdrDelay using default 2s; consider setting TdrDelay=30 for heavy Cycles frames.")
    except Exception:
        pass
    return info


def find_blender(explicit_path):
    if explicit_path and os.path.exists(explicit_path):
        return explicit_path
    found = shutil.which("blender")
    if found:
        return found
    candidates = []
    if platform.system() == "Windows":
        pf = os.environ.get("ProgramFiles", r"C:\Program Files")
        for ver in ("5.3", "5.2", "5.1", "5.0", "4.5", "4.4"):
            candidates.append(os.path.join(pf, "Blender Foundation", f"Blender {ver}", "blender.exe"))
    elif platform.system() == "Darwin":
        candidates.append("/Applications/Blender.app/Contents/MacOS/Blender")
    else:
        candidates.extend(["/snap/bin/blender", "/usr/bin/blender", "/usr/local/bin/blender"])
    for c in candidates:
        if os.path.exists(c):
            return c
    return None


def probe_blender_runtime(blender_bin):
    ver_proc = subprocess.run([blender_bin, "--version"], capture_output=True, text=True, timeout=20)
    ver_line = (ver_proc.stdout or "").splitlines()[0] if ver_proc.stdout else ""
    m = re.search(r"Blender\s+(\d+)\.(\d+)\.(\d+)", ver_line)
    ver_tuple = tuple(int(x) for x in m.groups()) if m else (0, 0, 0)

    advisories = []
    blackwell_compatible = True
    if ver_tuple == (5, 3, 0):
        blackwell_compatible = False
        advisories.append("FAIL: Blender 5.3.0 is blocked on Blackwell due to #166913/#166795 — upgrade to Blender 5.3.1+ or 5.2 LTS.")
    elif ver_tuple < (4, 4, 0):
        blackwell_compatible = False
        advisories.append(f"FAIL: Blender {ver_tuple} cannot run Blackwell sm_120 Cycles OptiX — use Blender 4.5 LTS / 5.2 LTS / 5.3.1+.")
    else:
        advisories.append(f"OK: Blender {ver_tuple[0]}.{ver_tuple[1]}.{ver_tuple[2]} is certified for RayFlock Blackwell.")

    # Locate optional in-repo blender probe script, otherwise report CLI-only version check
    repo_probe = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "..", "blender", "runtime", "probe_node.py"))
    runtime_probe = None
    if os.path.exists(repo_probe):
        env = os.environ.copy()
        if platform.system() == "Linux":
            env.pop("DISPLAY", None)
            env.pop("WAYLAND_DISPLAY", None)
            env["VK_LOADER_DRIVERS_DISABLE"] = "*lavapipe*,*lvp*,*swrast*"
        with tempfile.TemporaryDirectory(prefix="rf_bw_probe_") as td:
            t0 = time.perf_counter()
            p = subprocess.run(
                [blender_bin, "--background", "--factory-startup", "--disable-autoexec", "--python", repo_probe, "--", td],
                capture_output=True,
                text=True,
                env=env,
                timeout=600,
            )
            elapsed_ms = round((time.perf_counter() - t0) * 1000.0, 2)
            runtime_probe = {
                "returncode": p.returncode,
                "elapsed_ms": elapsed_ms,
                "stdout_tail": p.stdout[-2000:],
                "stderr_tail": p.stderr[-1000:],
            }
    return {
        "binary": blender_bin,
        "version_line": ver_line,
        "version": list(ver_tuple),
        "blackwell_compatible": blackwell_compatible,
        "advisories": advisories,
        "runtime_probe": runtime_probe,
    }


def main():
    parser = argparse.ArgumentParser(description="RayFlock RTX PRO 4000 Blackwell SFF Probe (E10)")
    parser.add_argument("--blender", default="", help="Explicit path to Blender executable")
    parser.add_argument("--json-out", default="", help="Optional path to save JSON report")
    args = parser.parse_args()

    blender_bin = find_blender(args.blender)
    report = {
        "probe": "rayflock_blackwell_probe_e10",
        "host": {
            "hostname": platform.node(),
            "os": platform.system(),
            "release": platform.release(),
            "arch": platform.machine(),
            "python": platform.python_version(),
        },
        "windows_session": probe_windows_session(),
        "nvidia": probe_nvidia_smi(),
        "blender": probe_blender_runtime(blender_bin) if blender_bin else {"found": False, "advisories": ["WARN: Blender executable not found; install Blender 5.3.1+ / 5.2 LTS / 4.5 LTS"]},
    }

    if args.json_out:
        with open(args.json_out, "w", encoding="utf-8") as f:
            json.dump(report, f, indent=2)
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
