#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# RayFlock 1-Minute Turnkey Quickstart for Linux NVIDIA RTX PRO 4000 Blackwell SFF
# Workstations (tested on Fedora 44 / RHEL & Ubuntu 24.04 LTS).
#
# Enforces all Blackwell sm_120 hardware/software gates:
#   - NVIDIA R580+ driver for Blender 5.3.1 CUDA 13 (R570+ min for 4.5 LTS / 5.2 LTS)
#   - Blocks Blender 5.3.0 (#166913/#166795) and Blender 4.2 LTS (< 4.4.0)
#   - Treats 70W SwPowerCap as healthy envelope; warns on HwThermalSlowdown; blocks ECC > 0
#   - Runs scripts/m0/blackwell_probe.py headless (DISPLAY/WAYLAND_DISPLAY unset, swrast disabled)
#   - Configures persistent OPTIX_CACHE_PATH and starts systemd / docker / foreground worker
#
# Usage:
#   ./blackwell-linux-1min-quickstart.sh --manager https://192.168.8.10:8443 --pin 482910
#   ./blackwell-linux-1min-quickstart.sh --manager https://192.168.8.10:8443 --join-token rf_join_xxx --mode systemd

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
PROBE_SCRIPT="${REPO_ROOT}/scripts/m0/blackwell_probe.py"

MANAGER_URL="${RAYFLOCK_MANAGER:-}"
PIN=""
JOIN_TOKEN=""
BLENDER_BIN=""
RAYFLOCK_BIN=""
MODE="foreground" # foreground | systemd | docker
OPTIX_CACHE_DIR=""
DATA_DIR=""
VRAM_RESERVE_MB="1024"
SKIP_PROBE=0

usage() {
  cat <<'EOF'
RayFlock Linux RTX PRO 4000 Blackwell SFF 1-Minute Quickstart (Fedora / Ubuntu)

Options:
  --manager URL           Manager URL (e.g. https://192.168.8.10:8443); omit for LAN mDNS
  --pin 6-DIGIT-PIN       Pair worker with a 6-digit pairing PIN
  --join-token TOKEN      Pair worker with a single-use rf_join_ token
  --blender PATH          Explicit path to Blender binary (auto-detected if omitted)
  --binary PATH           Explicit path to rayflock binary (auto-detected if omitted)
  --mode MODE             Launch mode: foreground (default) | systemd | docker
  --optix-cache DIR       Persistent OPTIX_CACHE_PATH directory
  --data-dir DIR          Worker state/CAS directory
  --vram-reserve-mb N     VRAM reserve in MB (default: 1024)
  --skip-probe            Skip executing scripts/m0/blackwell_probe.py
  -h, --help              Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --manager)         MANAGER_URL="$2"; shift 2 ;;
    --pin)             PIN="$2"; shift 2 ;;
    --join-token)      JOIN_TOKEN="$2"; shift 2 ;;
    --blender)         BLENDER_BIN="$2"; shift 2 ;;
    --binary)          RAYFLOCK_BIN="$2"; shift 2 ;;
    --mode)            MODE="$2"; shift 2 ;;
    --optix-cache)     OPTIX_CACHE_DIR="$2"; shift 2 ;;
    --data-dir)        DATA_DIR="$2"; shift 2 ;;
    --vram-reserve-mb) VRAM_RESERVE_MB="$2"; shift 2 ;;
    --skip-probe)      SKIP_PROBE=1; shift ;;
    -h|--help)         usage; exit 0 ;;
    *)                 echo "[RayFlock] ERROR: Unknown option: $1" >&2; usage; exit 1 ;;
  esac
done

if [[ "$(uname -s)" != "Linux" ]]; then
  echo "[RayFlock] ERROR: This quickstart is for Linux workstations only." >&2
  exit 1
fi

if [[ -n "${PIN}" && -n "${JOIN_TOKEN}" ]]; then
  echo "[RayFlock] ERROR: Specify either --pin or --join-token, not both." >&2
  exit 1
fi

case "${MODE}" in
  foreground|systemd|docker) ;;
  *) echo "[RayFlock] ERROR: --mode must be foreground, systemd, or docker." >&2; exit 1 ;;
esac

step() { printf '\n==> %s\n' "$1"; }
ok()   { printf '  [OK]   %s\n' "$1"; }
warn() { printf '  [WARN] %s\n' "$1" >&2; }
fail() { printf '  [FAIL] %s\n' "$1" >&2; }

DISTRO="Linux"
if [[ -r /etc/os-release ]]; then
  # shellcheck disable=SC1091
  . /etc/os-release
  DISTRO="${PRETTY_NAME:-${NAME:-Linux}}"
fi

echo "========================================================================"
echo " RayFlock — Linux RTX PRO 4000 Blackwell SFF 1-Minute Quickstart"
echo " Host: $(hostname) | Distro: ${DISTRO}"
echo "========================================================================"

# Step 1: Verify NVIDIA Blackwell hardware, driver R580+, ECC=0, and nvidia-persistenced
step "Step 1/6 — Verifying NVIDIA Blackwell GPU, R580+ driver, and ECC health"

if ! command -v nvidia-smi >/dev/null 2>&1; then
  fail "nvidia-smi not found. Install the NVIDIA Linux R580+ open kernel driver first."
  exit 1
fi

SMI_ROWS="$(nvidia-smi --query-gpu=name,driver_version,memory.total,power.limit,clocks_event_reasons.sw_power_cap,clocks_event_reasons.hw_thermal_slowdown,ecc.errors.uncorrected.aggregate.total --format=csv,noheader,nounits 2>/dev/null || \
  nvidia-smi --query-gpu=name,driver_version,memory.total,power.limit --format=csv,noheader,nounits)"

MIN_DRIVER_MAJOR=9999
while IFS= read -r row; do
  [[ -z "${row}" ]] && continue
  IFS=',' read -r gpu_name drv_ver mem_mb pwr_lim sw_cap hw_therm ecc_err <<< "${row}"
  gpu_name="$(echo "${gpu_name}" | xargs)"
  drv_ver="$(echo "${drv_ver}" | xargs)"
  mem_mb="$(echo "${mem_mb}" | xargs)"
  pwr_lim="$(echo "${pwr_lim}" | xargs)"
  sw_cap="$(echo "${sw_cap:-}" | xargs)"
  hw_therm="$(echo "${hw_therm:-}" | xargs)"
  ecc_err="$(echo "${ecc_err:-0}" | xargs)"

  drv_major="${drv_ver%%.*}"
  if [[ "${drv_major}" =~ ^[0-9]+$ ]] && (( drv_major < MIN_DRIVER_MAJOR )); then
    MIN_DRIVER_MAJOR="${drv_major}"
  fi

  echo "  GPU: ${gpu_name} | VRAM: ${mem_mb} MiB | Driver: ${drv_ver} | Limit: ${pwr_lim} W"

  if [[ "${ecc_err}" =~ ^[0-9]+$ ]] && (( ecc_err > 0 )); then
    fail "Uncorrected ECC errors detected (${ecc_err}) on ${gpu_name}. Hardware check required!"
    exit 1
  fi
  if [[ "${sw_cap,,}" == "active" ]]; then
    ok "SwPowerCap active — healthy normal power envelope for 70W RTX PRO 4000 Blackwell SFF."
  fi
  if [[ "${hw_therm,,}" == "active" ]]; then
    warn "HwThermalSlowdown active — inspect SFF chassis ventilation."
  fi
done <<< "${SMI_ROWS}"

if (( MIN_DRIVER_MAJOR < 570 )); then
  fail "NVIDIA driver R${MIN_DRIVER_MAJOR} < R570. Blackwell sm_120 requires R570+ (R580+ for Blender 5.3.1 CUDA 13)."
  exit 1
elif (( MIN_DRIVER_MAJOR < 580 )); then
  warn "NVIDIA driver R${MIN_DRIVER_MAJOR} < R580 (OK for Blender 4.5/5.2; upgrade to R580+ for Blender 5.3.1 CUDA 13)."
else
  ok "NVIDIA driver R${MIN_DRIVER_MAJOR} satisfies R580+ CUDA 13 / Blackwell gate."
fi

if command -v systemctl >/dev/null 2>&1; then
  if systemctl is-active --quiet nvidia-persistenced.service 2>/dev/null; then
    ok "nvidia-persistenced.service is active."
  else
    warn "nvidia-persistenced.service is not active. Enable it to avoid cold GPU init delays:"
    echo "         sudo systemctl enable --now nvidia-persistenced.service"
  fi
fi

# Step 2: Locate Blender and enforce Blackwell version gate (skip for docker mode where image ships 5.3.1)
step "Step 2/6 — Checking Blender runtime (Blackwell hard gate)"

find_blender() {
  if [[ -n "${BLENDER_BIN}" && -x "${BLENDER_BIN}" ]]; then
    echo "${BLENDER_BIN}"; return 0
  fi
  if command -v blender >/dev/null 2>&1; then
    command -v blender; return 0
  fi
  for cand in /opt/blender/blender /usr/local/bin/blender /usr/bin/blender /snap/bin/blender; do
    if [[ -x "${cand}" ]]; then echo "${cand}"; return 0; fi
  done
  return 1
}

if [[ "${MODE}" != "docker" ]]; then
  BLENDER_BIN="$(find_blender)" || {
    fail "Blender executable not found. Install Blender 5.3.1+ (recommended), 5.2 LTS, or 4.5 LTS."
    exit 1
  }
  VER_LINE="$("${BLENDER_BIN}" --version | head -n 1)"
  if [[ "${VER_LINE}" =~ Blender[[:space:]]+([0-9]+)\.([0-9]+)\.([0-9]+) ]]; then
    B_MAJ="${BASH_REMATCH[1]}"
    B_MIN="${BASH_REMATCH[2]}"
    B_PAT="${BASH_REMATCH[3]}"
  else
    fail "Could not parse Blender version from: ${VER_LINE}"
    exit 1
  fi

  if (( B_MAJ == 5 && B_MIN == 3 && B_PAT == 0 )); then
    fail "Blender 5.3.0 is BLOCKED on NVIDIA Blackwell (upstream bugs #166913 / #166795). Upgrade to 5.3.1+."
    exit 1
  fi
  if (( B_MAJ < 4 || (B_MAJ == 4 && B_MIN < 4) )); then
    fail "Blender ${B_MAJ}.${B_MIN}.${B_PAT} (e.g. 4.2 LTS) cannot run Blackwell sm_120 Cycles OptiX. Use 5.3.1+, 5.2 LTS, or 4.5 LTS."
    exit 1
  fi
  if (( B_MAJ >= 5 && B_MIN >= 3 && MIN_DRIVER_MAJOR < 580 )); then
    fail "Blender ${B_MAJ}.${B_MIN}.${B_PAT} requires NVIDIA R580+ (CUDA 13) on Blackwell; detected R${MIN_DRIVER_MAJOR}."
    exit 1
  fi
  ok "Certified Blender ${B_MAJ}.${B_MIN}.${B_PAT} verified at ${BLENDER_BIN}"
else
  if (( MIN_DRIVER_MAJOR < 580 )); then
    fail "Docker mode ships Blender 5.3.1 (CUDA 13), which requires NVIDIA R580+ on Blackwell; detected R${MIN_DRIVER_MAJOR}."
    exit 1
  fi
  ok "Docker mode selected — container ships certified Blender 5.3.1 Linux runtime."
fi

# Step 3: Run headless E10 probe (DISPLAY/WAYLAND_DISPLAY unset + Vulkan swrast blocked)
step "Step 3/6 — Running headless Blackwell readiness probe (zero Xvfb, swrast exit 78 guard)"

if [[ "${SKIP_PROBE}" -eq 0 && "${MODE}" != "docker" && -f "${PROBE_SCRIPT}" ]] && command -v python3 >/dev/null 2>&1; then
  PROBE_OUT="/tmp/rayflock_blackwell_probe.json"
  env -u DISPLAY -u WAYLAND_DISPLAY \
    VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*" \
    python3 "${PROBE_SCRIPT}" --blender "${BLENDER_BIN}" --json-out "${PROBE_OUT}" >/dev/null
  ok "blackwell_probe.py completed; JSON report saved to ${PROBE_OUT}"
else
  warn "Skipping blackwell_probe.py (docker mode, --skip-probe, or python3/script unavailable)."
fi

# Step 4: Check GPU device nodes & FICLONE CoW filesystem support
step "Step 4/6 — Checking GPU device permissions & filesystem CoW (FICLONE)"

if [[ -e /dev/nvidia0 && -e /dev/dri/renderD128 ]]; then
  ok "Hardware GPU device nodes present (/dev/nvidia0, /dev/dri/renderD128)."
else
  warn "Expected /dev/nvidia0 and /dev/dri/renderD128; verify driver and video/render group membership."
fi

if [[ -z "${OPTIX_CACHE_DIR}" ]]; then
  if [[ "${MODE}" == "foreground" ]]; then
    OPTIX_CACHE_DIR="${HOME}/.cache/rayflock/optix"
  else
    OPTIX_CACHE_DIR="/var/cache/rayflock/optix"
  fi
fi

if [[ -z "${DATA_DIR}" ]]; then
  if [[ "${MODE}" == "foreground" ]]; then
    DATA_DIR="${HOME}/.local/share/rayflock/worker"
  else
    DATA_DIR="/var/lib/rayflock/worker"
  fi
fi

mkdir -p "${OPTIX_CACHE_DIR}" "${DATA_DIR}" 2>/dev/null || true
FS_TYPE="$(df -T "${DATA_DIR}" 2>/dev/null | awk 'NR==2 {print $2}' || echo "unknown")"
case "${FS_TYPE}" in
  btrfs|xfs)
    ok "Filesystem '${FS_TYPE}' on ${DATA_DIR} supports Linux FICLONE zero-copy CoW sandboxes."
    ;;
  *)
    warn "Filesystem '${FS_TYPE}' on ${DATA_DIR} does not support FICLONE (RayFlock will fall back to hardlink/copy)."
    ;;
esac

# Step 5: Configure OPTIX_CACHE_PATH and deploy chosen mode
step "Step 5/6 — Deploying RayFlock Worker (mode=${MODE})"

export OPTIX_CACHE_PATH="${OPTIX_CACHE_DIR}"
export VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"
unset DISPLAY WAYLAND_DISPLAY || true
ok "OPTIX_CACHE_PATH=${OPTIX_CACHE_PATH}"

if [[ "${MODE}" == "docker" ]]; then
  if ! command -v docker >/dev/null 2>&1; then
    fail "docker not found in PATH."
    exit 1
  fi
  if [[ -z "${MANAGER_URL}" ]]; then
    fail "Docker bridge mode requires --manager."
    exit 1
  fi
  if [[ "${EUID}" -eq 0 ]]; then
    install -d -m 0700 -o 10001 -g 10001 "${DATA_DIR}" "${OPTIX_CACHE_DIR}"
  fi
  if [[ ! -d "${DATA_DIR}" || ! -d "${OPTIX_CACHE_DIR}" ]]; then
    fail "Create the worker and OptiX directories for UID 10001 before starting Docker."
    exit 1
  fi
  echo "  Launching Docker NVIDIA worker via deploy/linux/docker-compose.yml..."
  RAYFLOCK_MANAGER="${MANAGER_URL}" \
  RAYFLOCK_WORKER_HOSTNAME="$(hostname -s)" \
  RAYFLOCK_PIN="${PIN}" \
  RAYFLOCK_JOIN_TOKEN="${JOIN_TOKEN}" \
  RAYFLOCK_OPTIX_CACHE_HOST="${OPTIX_CACHE_DIR}" \
  RAYFLOCK_WORKER_DATA_HOST="${DATA_DIR}" \
  RAYFLOCK_VRAM_RESERVE_MB="${VRAM_RESERVE_MB}" \
  docker compose -f "${SCRIPT_DIR}/docker-compose.yml" up -d --build rayflock-worker-nvidia
  ok "Docker container rayflock-worker-nvidia started."
else
  # Resolve rayflock binary for foreground or systemd mode
  if [[ -z "${RAYFLOCK_BIN}" ]]; then
    if command -v rayflock >/dev/null 2>&1; then
      RAYFLOCK_BIN="$(command -v rayflock)"
    elif [[ -x "${REPO_ROOT}/bin/rayflock" ]]; then
      RAYFLOCK_BIN="${REPO_ROOT}/bin/rayflock"
    elif [[ -x "/usr/local/bin/rayflock" ]]; then
      RAYFLOCK_BIN="/usr/local/bin/rayflock"
    else
      fail "rayflock binary not found. Build with 'make build' or pass --binary."
      exit 1
    fi
  fi
  ok "Using rayflock binary: ${RAYFLOCK_BIN}"

  TOKEN_FILE="${DATA_DIR}/worker.token"
  SCRIPTS_DIR="${RAYFLOCK_BLENDER_SCRIPTS:-${REPO_ROOT}/blender}"
  if [[ ! -f "${SCRIPTS_DIR}/runtime/probe_node.py" ]]; then
    fail "Extract the GPL runtime and set RAYFLOCK_BLENDER_SCRIPTS to its blender directory."
    exit 1
  fi
  if [[ "${MODE}" == "systemd" && "${EUID}" -ne 0 ]]; then
    fail "--mode systemd requires root privileges (re-run with sudo)."
    exit 1
  fi
  if [[ "${MODE}" == "systemd" ]]; then
    id -u rayflock >/dev/null 2>&1 || useradd --system --home-dir /var/lib/rayflock --shell /usr/sbin/nologin -G video,render rayflock
    if [[ ! "${RAYFLOCK_BIN}" -ef /usr/local/bin/rayflock ]]; then
      install -m 0755 "${RAYFLOCK_BIN}" /usr/local/bin/rayflock
    fi
    install -d -m 0755 /opt/rayflock/blender
    if [[ ! "${SCRIPTS_DIR}" -ef /opt/rayflock/blender ]]; then
      for item in LICENSE adapters runtime live_session finalizer asset_tracer; do
        cp -R "${SCRIPTS_DIR}/${item}" /opt/rayflock/blender/
      done
    fi
    install -d -m 0750 -o rayflock -g rayflock "${DATA_DIR}" "${OPTIX_CACHE_DIR}"
    if [[ -n "${PIN}" || -n "${JOIN_TOKEN}" ]]; then
      JOIN_ARGS=("worker" "join" "--data-dir" "${DATA_DIR}" "--token-file" "${TOKEN_FILE}")
      [[ -n "${MANAGER_URL}" ]] && JOIN_ARGS+=("--manager" "${MANAGER_URL}")
      [[ -n "${PIN}" ]]         && JOIN_ARGS+=("--pin" "${PIN}")
      [[ -n "${JOIN_TOKEN}" ]]  && JOIN_ARGS+=("--join-token" "${JOIN_TOKEN}")
      echo "  Pairing worker with Manager as service user 'rayflock'..."
      su -s /bin/sh rayflock -c "$(printf '%q ' /usr/local/bin/rayflock "${JOIN_ARGS[@]}")"
      ok "Worker paired; credentials stored under ${DATA_DIR}."
    fi
    if [[ ! -s "${TOKEN_FILE}" ]]; then
      fail "Supply --pin or --join-token to enroll the service."
      exit 1
    fi
    install -d -m 0755 /etc/rayflock
    cat > /etc/rayflock/worker.env <<EOF
RAYFLOCK_DATA_DIR=${DATA_DIR}
RAYFLOCK_BLENDER_SCRIPTS=/opt/rayflock/blender
RAYFLOCK_BLENDER_BIN=${BLENDER_BIN}
RAYFLOCK_VRAM_RESERVE_MB=${VRAM_RESERVE_MB}
OPTIX_CACHE_PATH=${OPTIX_CACHE_DIR}
EOF
    if [[ -n "${MANAGER_URL}" ]]; then
      echo "RAYFLOCK_MANAGER=${MANAGER_URL}" >> /etc/rayflock/worker.env
    fi
    cp "${SCRIPT_DIR}/rayflock-worker.service" /etc/systemd/system/rayflock-worker.service
    systemctl daemon-reload
    systemctl enable --now rayflock-worker.service
    ok "systemd service rayflock-worker.service enabled and started."
    echo "  Inspect logs: journalctl -u rayflock-worker.service -f"
  else
    if [[ -n "${PIN}" || -n "${JOIN_TOKEN}" ]]; then
      JOIN_ARGS=("worker" "join" "--data-dir" "${DATA_DIR}" "--token-file" "${TOKEN_FILE}")
      [[ -n "${MANAGER_URL}" ]] && JOIN_ARGS+=("--manager" "${MANAGER_URL}")
      [[ -n "${PIN}" ]]         && JOIN_ARGS+=("--pin" "${PIN}")
      [[ -n "${JOIN_TOKEN}" ]]  && JOIN_ARGS+=("--join-token" "${JOIN_TOKEN}")
      echo "  Pairing worker with Manager..."
      "${RAYFLOCK_BIN}" "${JOIN_ARGS[@]}"
      ok "Worker paired; credentials stored under ${DATA_DIR}."
    fi
    step "Step 6/6 — Starting RayFlock Worker in foreground (Ctrl+C to stop)"
    WORKER_ARGS=("worker" "--data-dir" "${DATA_DIR}" "--token-file" "${TOKEN_FILE}" "--blender-scripts-dir" "${SCRIPTS_DIR}" "--blender" "${BLENDER_BIN}" "--vram-reserve-mb" "${VRAM_RESERVE_MB}")
    [[ -n "${MANAGER_URL}" ]] && WORKER_ARGS+=("--manager" "${MANAGER_URL}")
    exec "${RAYFLOCK_BIN}" "${WORKER_ARGS[@]}"
  fi
fi

step "Step 6/6 — Blackwell SFF Linux Worker Ready"
ok "First Cycles OptiX job warms Blackwell sm_120 PTX kernels into ${OPTIX_CACHE_DIR} (up to 10-min grace window)."
ok "Run 'rayflock doctor' anytime for a redacted health & telemetry check."
