#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Builds self-contained macOS .app bundles:
#   dist/RayFlock Controller.app
#   dist/RayFlock Worker.app
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
MAC_DIR="${ROOT_DIR}/desktop/macos"
DIST_DIR="${ROOT_DIR}/dist"
VERSION="${VERSION:-0.1.0}"
ARCH="$(uname -m)"

if [[ "${ARCH}" == "arm64" ]]; then
  GO_BIN="${DIST_DIR}/rayflock_darwin_arm64"
else
  GO_BIN="${DIST_DIR}/rayflock_darwin_amd64"
fi

if [[ ! -x "${GO_BIN}" ]]; then
  echo "[RayFlock] ERROR: Missing ${GO_BIN}. Build the Go binary first." >&2
  exit 1
fi

TMP_BUILD="$(mktemp -d /tmp/rf-macos-XXXXXX)"
MOD_CACHE="/tmp/rf-swift-modcache"
mkdir -p "${MOD_CACHE}"
trap 'rm -rf "${TMP_BUILD}"' EXIT

generate_icns() {
  local accent_hex="$1"
  local badge_char="$2"
  local out_icns="$3"
  local iconset="${TMP_BUILD}/icon_${badge_char}.iconset"
  mkdir -p "${iconset}"

  python3 - "${iconset}/icon_512x512@2x.png" "${accent_hex}" "${badge_char}" <<'PY'
import math, struct, sys, zlib

out_path, accent_hex, badge = sys.argv[1], sys.argv[2], sys.argv[3]
W = H = 1024
ar = int(accent_hex[0:2], 16)
ag = int(accent_hex[2:4], 16)
ab = int(accent_hex[4:6], 16)

rows = []
cx, cy = W / 2.0, H / 2.0
for y in range(H):
    row = bytearray()
    row.append(0)
    ny = (y - cy) / (H * 0.44)
    for x in range(W):
        nx = (x - cx) / (W * 0.44)
        # macOS superellipse squircle mask.
        sq = (abs(nx) ** 4.4) + (abs(ny) ** 4.4)
        if sq > 1.0:
            row.extend((0, 0, 0, 0))
            continue
        alpha = 255
        if sq > 0.96:
            alpha = int(max(0.0, min(1.0, (1.0 - sq) / 0.04)) * 255)
        # Deep slate gradient background.
        t = y / H
        r = int(16 + t * 14)
        g = int(22 + t * 18)
        b = int(36 + t * 24)

        # Glowing central prism triangle + 3 ray nodes.
        px, py = (x - cx) / 310.0, (cy - y) / 310.0
        # Subtle radial accent glow.
        dist = math.hypot(px, py)
        glow = max(0.0, 1.0 - dist * 0.85) ** 2.2
        r = min(255, int(r + ar * glow * 0.32))
        g = min(255, int(g + ag * glow * 0.32))
        b = min(255, int(b + ab * glow * 0.32))

        # Triangle edges: apex (0, 0.72), bottom-left (-0.70, -0.52), bottom-right (0.70, -0.52)
        def seg_dist(x0, y0, x1, y1):
            dx, dy = x1 - x0, y1 - y0
            u = max(0.0, min(1.0, ((px - x0) * dx + (py - y0) * dy) / (dx * dx + dy * dy)))
            return math.hypot(px - (x0 + u * dx), py - (y0 + u * dy))

        d_edge = min(
            seg_dist(0.0, 0.72, -0.70, -0.52),
            seg_dist(-0.70, -0.52, 0.70, -0.52),
            seg_dist(0.70, -0.52, 0.0, 0.72),
        )
        d_nodes = min(
            math.hypot(px - 0.0, py - 0.16),
            math.hypot(px + 0.28, py + 0.24),
            math.hypot(px - 0.28, py + 0.24),
        )
        if d_edge < 0.065 or d_nodes < 0.10:
            blend = 1.0
            if d_edge < 0.065:
                r, g, b = ar, ag, ab
            if d_nodes < 0.10:
                r, g, b = 242, 248, 255
        elif d_edge < 0.09:
            k = (0.09 - d_edge) / 0.025
            r = int(r * (1 - k) + ar * k)
            g = int(g * (1 - k) + ag * k)
            b = int(b * (1 - k) + ab * k)
        row.extend((r, g, b, alpha))
    rows.append(bytes(row))

raw = b"".join(rows)
def chunk(tag, data):
    return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", zlib.crc32(tag + data) & 0xFFFFFFFF)

ihdr = struct.pack(">IIBBBBB", W, H, 8, 6, 0, 0, 0)
png = b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", ihdr) + chunk(b"IDAT", zlib.compress(raw, 6)) + chunk(b"IEND", b"")
with open(out_path, "wb") as f:
    f.write(png)
PY

  local src="${iconset}/icon_512x512@2x.png"
  sips -z 16 16 "${src}" --out "${iconset}/icp4.png" >/dev/null
  sips -z 32 32 "${src}" --out "${iconset}/icp5.png" >/dev/null
  sips -z 64 64 "${src}" --out "${iconset}/icp6.png" >/dev/null
  sips -z 128 128 "${src}" --out "${iconset}/ic07.png" >/dev/null
  sips -z 256 256 "${src}" --out "${iconset}/ic08.png" >/dev/null
  sips -z 512 512 "${src}" --out "${iconset}/ic09.png" >/dev/null
  cp "${src}" "${iconset}/ic10.png"
  python3 - "${iconset}" "${out_icns}" <<'PY'
import pathlib, struct, sys
iconset = pathlib.Path(sys.argv[1])
out = pathlib.Path(sys.argv[2])
chunks = bytearray()
for tag in (b"icp4", b"icp5", b"icp6", b"ic07", b"ic08", b"ic09", b"ic10"):
    data = (iconset / f"{tag.decode()}.png").read_bytes()
    chunks += tag + struct.pack(">I", len(data) + 8) + data
out.write_bytes(b"icns" + struct.pack(">I", len(chunks) + 8) + chunks)
PY
}

assemble_app() {
  local app_name="$1"
  local exec_name="$2"
  local bundle_id="$3"
  local swift_src="$4"
  local accent_hex="$5"
  local badge="$6"

  local app_dir="${DIST_DIR}/${app_name}.app"
  rm -rf "${app_dir}"
  mkdir -p "${app_dir}/Contents/MacOS" "${app_dir}/Contents/Resources/bin" "${app_dir}/Contents/Resources/blender"

  echo "[RayFlock] Compiling ${app_name} (${ARCH})..."
  swiftc -swift-version 5 -O \
    -module-cache-path "${MOD_CACHE}" \
    -framework Cocoa -framework WebKit -framework Security \
    "${MAC_DIR}/RayFlockCommon.swift" "${swift_src}" \
    -o "${app_dir}/Contents/MacOS/${exec_name}"

  echo "[RayFlock] Generating AppIcon.icns for ${app_name}..."
  generate_icns "${accent_hex}" "${badge}" "${app_dir}/Contents/Resources/AppIcon.icns"

  cp "${GO_BIN}" "${app_dir}/Contents/Resources/bin/rayflock"
  chmod +x "${app_dir}/Contents/Resources/bin/rayflock"

  if [[ ! -f "${DIST_DIR}/rayflock_blender_runtime.tar.gz" ]]; then
    echo "[RayFlock] ERROR: Missing ${DIST_DIR}/rayflock_blender_runtime.tar.gz. Run deploy/package_runtime.py first." >&2
    exit 1
  fi
  tar -xzf "${DIST_DIR}/rayflock_blender_runtime.tar.gz" -C "${app_dir}/Contents/Resources/blender" --strip-components=1
  if [[ -f "${DIST_DIR}/rayflock_blender_extension.zip" ]]; then
    cp "${DIST_DIR}/rayflock_blender_extension.zip" "${app_dir}/Contents/Resources/rayflock_blender_extension.zip"
  fi

  cat > "${app_dir}/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>en</string>
  <key>CFBundleExecutable</key>
  <string>${exec_name}</string>
  <key>CFBundleIconFile</key>
  <string>AppIcon</string>
  <key>CFBundleIdentifier</key>
  <string>${bundle_id}</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>${app_name}</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${VERSION}</string>
  <key>CFBundleVersion</key>
  <string>${VERSION}</string>
  <key>LSMinimumSystemVersion</key>
  <string>13.0</string>
  <key>NSHighResolutionCapable</key>
  <true/>
  <key>NSLocalNetworkUsageDescription</key>
  <string>RayFlock discovers and connects to render nodes on your local network.</string>
  <key>NSBonjourServices</key>
  <array>
    <string>_rayflock._tcp</string>
  </array>
</dict>
</plist>
EOF

  codesign --force --deep --sign - "${app_dir}" >/dev/null 2>&1 || true
  echo "[RayFlock] Built ${app_dir}"
}

assemble_app "RayFlock Controller" "RayFlockController" "com.rayflock.controller" "${MAC_DIR}/RayFlockControllerApp.swift" "38bdf8" "C"
assemble_app "RayFlock Worker" "RayFlockWorker" "com.rayflock.workerapp" "${MAC_DIR}/RayFlockWorkerApp.swift" "34d399" "W"
