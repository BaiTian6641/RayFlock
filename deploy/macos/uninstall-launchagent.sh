#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Stops and uninstalls the RayFlock macOS Aqua LaunchAgent.
#
# Usage:
#   ./uninstall-launchagent.sh [--purge-cache] [--purge-config]

set -euo pipefail

LABEL="com.rayflock.worker"
TARGET_PLIST="${HOME}/Library/LaunchAgents/${LABEL}.plist"
DATA_DIR="${HOME}/Library/Application Support/RayFlock/worker"
CACHE_DIR="${HOME}/Library/Caches/RayFlock"
LOG_DIR="${HOME}/Library/Logs/RayFlock"

PURGE_CACHE=0
PURGE_CONFIG=0

usage() {
  cat <<'EOF'
RayFlock macOS Aqua LaunchAgent Uninstaller

Options:
  --purge-cache     Also delete ~/Library/Caches/RayFlock and logs
  --purge-config    Also delete ~/Library/Application Support/RayFlock/worker (credentials & CAS state)
  -h, --help        Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --purge-cache)  PURGE_CACHE=1; shift ;;
    --purge-config) PURGE_CONFIG=1; shift ;;
    -h|--help)      usage; exit 0 ;;
    *)              echo "[RayFlock] ERROR: Unknown option: $1" >&2; usage; exit 1 ;;
  esac
done

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "[RayFlock] ERROR: This uninstaller is for macOS (Darwin) only." >&2
  exit 1
fi

if [[ "${EUID}" -eq 0 ]]; then
  echo "[RayFlock] ERROR: Do NOT run with sudo/root. Run as the user who installed the LaunchAgent." >&2
  exit 1
fi

GUI_DOMAIN="gui/$(id -u)"

echo "[RayFlock] Unloading ${LABEL} from ${GUI_DOMAIN}..."
if ! launchctl bootout "${GUI_DOMAIN}/${LABEL}" 2>/dev/null; then
  if [[ -f "${TARGET_PLIST}" ]]; then
    launchctl unload -w "${TARGET_PLIST}" 2>/dev/null || true
  fi
fi

if [[ -f "${TARGET_PLIST}" ]]; then
  rm -f "${TARGET_PLIST}"
  echo "[RayFlock] Removed ${TARGET_PLIST}."
else
  echo "[RayFlock] LaunchAgent plist was not present at ${TARGET_PLIST}."
fi

if [[ "${PURGE_CACHE}" -eq 1 ]]; then
  rm -rf "${CACHE_DIR}" "${LOG_DIR}"
  echo "[RayFlock] Purged cache (${CACHE_DIR}) and logs (${LOG_DIR})."
else
  echo "[RayFlock] Preserved logs (${LOG_DIR}) and cache (${CACHE_DIR}). Pass --purge-cache to remove."
fi

if [[ "${PURGE_CONFIG}" -eq 1 ]]; then
  rm -rf "${DATA_DIR}"
  echo "[RayFlock] Purged worker config/credentials (${DATA_DIR})."
else
  echo "[RayFlock] Preserved worker config/credentials (${DATA_DIR}). Pass --purge-config to remove."
fi

echo "[RayFlock] Uninstall complete."
