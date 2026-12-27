#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Installs and starts the RayFlock Worker as a macOS Aqua LaunchAgent
# (LimitLoadToSessionType=Aqua, ProcessType=Interactive).
#
# Usage:
#   ./install-launchagent.sh [--manager https://192.168.1.10:8443] [--pin 482910 | --join-token rf_join_xxx]
#                            [--binary /usr/local/bin/rayflock] [--blender /Applications/Blender.app/Contents/MacOS/Blender]
#                            [--vram-reserve-mb 4096] [--idle-only]

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TEMPLATE_PLIST="${SCRIPT_DIR}/com.rayflock.worker.plist"
LABEL="com.rayflock.worker"
LAUNCH_AGENTS_DIR="${HOME}/Library/LaunchAgents"
TARGET_PLIST="${LAUNCH_AGENTS_DIR}/${LABEL}.plist"
DATA_DIR="${HOME}/Library/Application Support/RayFlock/worker"
LOG_DIR="${HOME}/Library/Logs/RayFlock"

BINARY_PATH=""
MANAGER_URL="${RAYFLOCK_MANAGER:-}"
SCRIPTS_DIR="${RAYFLOCK_BLENDER_SCRIPTS:-${SCRIPT_DIR}/../../blender}"
PIN=""
JOIN_TOKEN=""
BLENDER_PATH="/Applications/Blender.app/Contents/MacOS/Blender"
VRAM_RESERVE_MB="4096"
IDLE_ONLY=0
NO_START=0

usage() {
  cat <<'EOF'
RayFlock macOS Aqua LaunchAgent Installer

Options:
  --binary PATH           Path to rayflock binary (auto-detected if omitted)
  --manager URL           Manager URL (e.g. https://192.168.1.10:8443); omit for LAN mDNS
  --pin 6-DIGIT-PIN       Pair worker using a 6-digit pairing PIN
  --join-token TOKEN      Pair worker using a single-use rf_join_ token
  --blender-scripts-dir PATH  Directory containing runtime/, adapters/ and finalizer/
  --blender PATH          Path to Blender executable (default: /Applications/Blender.app/Contents/MacOS/Blender)
  --data-dir PATH         Worker data/CAS directory (default: ~/Library/Application Support/RayFlock/worker)
  --vram-reserve-mb N     Unified memory reserve for macOS desktop apps in MB (default: 4096)
  --idle-only             Start worker in Idle-Only auto-yield mode
  --no-start              Install plist without immediately starting the agent
  -h, --help              Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --binary)          BINARY_PATH="$2"; shift 2 ;;
    --manager)         MANAGER_URL="$2"; shift 2 ;;
    --pin)             PIN="$2"; shift 2 ;;
    --join-token)      JOIN_TOKEN="$2"; shift 2 ;;
    --blender-scripts-dir) SCRIPTS_DIR="$2"; shift 2 ;;
    --blender)         BLENDER_PATH="$2"; shift 2 ;;
    --data-dir)        DATA_DIR="$2"; shift 2 ;;
    --vram-reserve-mb) VRAM_RESERVE_MB="$2"; shift 2 ;;
    --idle-only)       IDLE_ONLY=1; shift ;;
    --no-start)        NO_START=1; shift ;;
    -h|--help)         usage; exit 0 ;;
    *)                 echo "[RayFlock] ERROR: Unknown option: $1" >&2; usage; exit 1 ;;
  esac
done

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "[RayFlock] ERROR: This installer is for macOS (Darwin) only." >&2
  exit 1
fi

if [[ "${EUID}" -eq 0 ]]; then
  echo "[RayFlock] ERROR: Do NOT run with sudo/root. Aqua LaunchAgents must be installed in your logged-in GUI user domain." >&2
  exit 1
fi

if [[ -n "${PIN}" && -n "${JOIN_TOKEN}" ]]; then
  echo "[RayFlock] ERROR: Specify either --pin or --join-token, not both." >&2
  exit 1
fi

resolve_binary() {
  if [[ -n "${BINARY_PATH}" && -x "${BINARY_PATH}" ]]; then
    echo "${BINARY_PATH}"
    return 0
  fi
  if command -v rayflock >/dev/null 2>&1; then
    command -v rayflock
    return 0
  fi
  local candidates=(
    "/opt/homebrew/bin/rayflock"
    "/usr/local/bin/rayflock"
    "${HOME}/.local/bin/rayflock"
    "${SCRIPT_DIR}/../../bin/rayflock"
  )
  for c in "${candidates[@]}"; do
    if [[ -x "${c}" ]]; then
      echo "$(cd "$(dirname "${c}")" && pwd)/$(basename "${c}")"
      return 0
    fi
  done
  return 1
}

RAYFLOCK_BIN="$(resolve_binary)" || {
  echo "[RayFlock] ERROR: rayflock binary not found. Pass --binary or install rayflock into /usr/local/bin or /opt/homebrew/bin." >&2
  exit 1
}
echo "[RayFlock] Using binary: ${RAYFLOCK_BIN}"

# Inspect Blender installation (informational warning if missing)
if [[ -x "${BLENDER_PATH}" ]]; then
  BLENDER_VER="$("${BLENDER_PATH}" --version | head -n 1 || true)"
  echo "[RayFlock] Detected Blender: ${BLENDER_VER} (${BLENDER_PATH})"
else
  echo "[RayFlock] WARN: Blender not found at '${BLENDER_PATH}'. Install Blender 5.3.1+ / 5.2 LTS / 4.5 LTS or pass --blender." >&2
fi

# Inspect Apple Silicon UMA info
ARCH="$(uname -m)"
if [[ "${ARCH}" == "arm64" ]]; then
  TOTAL_RAM_GB="$(( $(sysctl -n hw.memsize) / 1024 / 1024 / 1024 ))"
  echo "[RayFlock] Apple Silicon (${ARCH}) detected — ${TOTAL_RAM_GB} GB UMA (Metal/MetalRT + APFS Clonefile CoW + UMA pressure breaker enabled)."
fi

mkdir -p "${LAUNCH_AGENTS_DIR}" "${DATA_DIR}" "${LOG_DIR}"

POLICY_FILE="${DATA_DIR}/tray_policy.json"
if [[ ! -f "${POLICY_FILE}" && -n "${VRAM_RESERVE_MB}" ]]; then
  INIT_MODE="active"
  [[ "${IDLE_ONLY}" -eq 1 ]] && INIT_MODE="idle_only"
  python3 - "${POLICY_FILE}" "${INIT_MODE}" "${VRAM_RESERVE_MB}" <<'PY'
import json, os, sys
path, mode, vram = sys.argv[1], sys.argv[2], int(sys.argv[3])
days = ["mon", "tue", "wed", "thu", "fri", "sat", "sun"]
pol = {
    "schema_version": 1,
    "mode": mode,
    "idle_threshold_sec": 120,
    "schedule_grid": {d: [True] * 48 for d in days},
    "gpu_enabled": {},
    "vram_reserved_user_mb": vram,
    "cpu_thread_limit": 0,
    "pause_on_battery": True,
    "thermal_limit_c": 88.0,
    "allow_autoexec": False,
}
fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
with os.fdopen(fd, "w", encoding="utf-8") as f:
    json.dump(pol, f, indent=2)
PY
fi

SCRIPTS_DIR="$(cd "${SCRIPTS_DIR}" && pwd)"
if [[ ! -f "${SCRIPTS_DIR}/runtime/probe_node.py" ]]; then
  echo "Missing Blender runtime. Pass --blender-scripts-dir." >&2
  exit 1
fi
TOKEN_FILE="${DATA_DIR}/worker.token"
# Keep one-time credentials out of the persistent launch arguments.
if [[ -n "${PIN}" || -n "${JOIN_TOKEN}" ]]; then
  JOIN_ARGS=("worker" "join" "--data-dir" "${DATA_DIR}" "--token-file" "${TOKEN_FILE}")
  [[ -n "${MANAGER_URL}" ]] && JOIN_ARGS+=("--manager" "${MANAGER_URL}")
  [[ -n "${PIN}" ]]         && JOIN_ARGS+=("--pin" "${PIN}")
  [[ -n "${JOIN_TOKEN}" ]]  && JOIN_ARGS+=("--join-token" "${JOIN_TOKEN}")
  echo "[RayFlock] Pairing worker with Manager..."
  "${RAYFLOCK_BIN}" "${JOIN_ARGS[@]}"
fi

if [[ ! -s "${TOKEN_FILE}" ]]; then
  echo "Enroll first using --pin or --join-token." >&2
  exit 1
fi

if [[ ! -f "${TEMPLATE_PLIST}" ]]; then
  echo "[RayFlock] ERROR: Template plist missing at ${TEMPLATE_PLIST}" >&2
  exit 1
fi

cp "${TEMPLATE_PLIST}" "${TARGET_PLIST}"

PLIST_BUDDY="/usr/libexec/PlistBuddy"
if [[ ! -x "${PLIST_BUDDY}" ]]; then
  echo "[RayFlock] ERROR: /usr/libexec/PlistBuddy not found." >&2
  exit 1
fi

# Rebuild ProgramArguments cleanly via PlistBuddy (safe for paths with spaces)
"${PLIST_BUDDY}" -c "Delete :ProgramArguments" "${TARGET_PLIST}"
"${PLIST_BUDDY}" -c "Add :ProgramArguments array" "${TARGET_PLIST}"

idx=0
add_arg() {
  "${PLIST_BUDDY}" -c "Add :ProgramArguments:${idx} string $1" "${TARGET_PLIST}"
  idx=$((idx + 1))
}

add_arg "${RAYFLOCK_BIN}"
add_arg "worker"
add_arg "--data-dir"
add_arg "${DATA_DIR}"
add_arg "--token-file"
add_arg "${TOKEN_FILE}"
add_arg "--blender-scripts-dir"
add_arg "${SCRIPTS_DIR}"
add_arg "--tray-listen"
add_arg "127.0.0.1:8445"
if [[ -n "${MANAGER_URL}" ]]; then
  add_arg "--manager"
  add_arg "${MANAGER_URL}"
fi
if [[ -x "${BLENDER_PATH}" ]]; then
  add_arg "--blender"
  add_arg "${BLENDER_PATH}"
fi
if [[ "${IDLE_ONLY}" -eq 1 ]]; then
  add_arg "--idle-only"
fi

"${PLIST_BUDDY}" -c "Set :StandardOutPath ${LOG_DIR}/worker.out.log" "${TARGET_PLIST}"
"${PLIST_BUDDY}" -c "Set :StandardErrorPath ${LOG_DIR}/worker.err.log" "${TARGET_PLIST}"

plutil -lint "${TARGET_PLIST}" >/dev/null
echo "[RayFlock] Installed and validated ${TARGET_PLIST} (Session=Aqua, ProcessType=Interactive)."

if [[ "${NO_START}" -eq 0 ]]; then
  GUI_DOMAIN="gui/$(id -u)"
  launchctl bootout "${GUI_DOMAIN}/${LABEL}" 2>/dev/null || true
  launchctl bootstrap "${GUI_DOMAIN}" "${TARGET_PLIST}"
  launchctl enable "${GUI_DOMAIN}/${LABEL}" 2>/dev/null || true
  launchctl kickstart -k "${GUI_DOMAIN}/${LABEL}"
  echo "[RayFlock] Started ${LABEL} in ${GUI_DOMAIN}."
  echo "[RayFlock] Logs: tail -f \"${LOG_DIR}/worker.out.log\" \"${LOG_DIR}/worker.err.log\""
else
  echo "[RayFlock] Installed without starting (--no-start). Start later with:"
  echo "  launchctl bootstrap gui/$(id -u) \"${TARGET_PLIST}\""
fi
