// SPDX-License-Identifier: Apache-2.0
package tray

// trayDashboardHTML is a self-contained, zero-CDN loopback owner control panel
// for Windows, macOS, and Linux desktop RayFlock Worker nodes.
const trayDashboardHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<title>RayFlock Worker Tray — Owner Control Panel</title>
<style>
  :root {
    --bg: #0f1218;
    --panel: #171c26;
    --panel-alt: #1e2533;
    --border: #2a3346;
    --text: #e7ecf4;
    --muted: #93a1b8;
    --accent: #3b82f6;
    --green: #22c55e;
    --amber: #f59e0b;
    --red: #ef4444;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
    background: var(--bg);
    color: var(--text);
    line-height: 1.45;
  }
  header {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 16px 24px;
    background: var(--panel);
    border-bottom: 1px solid var(--border);
  }
  h1 { margin: 0; font-size: 18px; font-weight: 600; }
  .subtitle { color: var(--muted); font-size: 12px; }
  .badge {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 4px 10px;
    border-radius: 999px;
    font-size: 12px;
    font-weight: 600;
    background: var(--panel-alt);
    border: 1px solid var(--border);
  }
  .badge.ready { color: var(--green); border-color: rgba(34,197,94,0.45); }
  .badge.draining { color: var(--amber); border-color: rgba(245,158,11,0.45); }
  .badge.paused { color: var(--muted); }
  .badge.error { color: var(--red); border-color: rgba(239,68,68,0.5); }
  main {
    max-width: 1120px;
    margin: 0 auto;
    padding: 20px 24px 40px;
    display: grid;
    gap: 16px;
  }
  .grid-2 {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(320px, 1fr));
    gap: 16px;
  }
  .card {
    background: var(--panel);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 16px 18px;
  }
  .card h2 {
    margin: 0 0 12px;
    font-size: 14px;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    color: var(--muted);
  }
  .btn-row { display: flex; flex-wrap: wrap; gap: 8px; }
  button {
    background: var(--panel-alt);
    color: var(--text);
    border: 1px solid var(--border);
    border-radius: 7px;
    padding: 8px 14px;
    font-size: 13px;
    font-weight: 500;
    cursor: pointer;
  }
  button:hover { border-color: var(--accent); }
  button.primary { background: var(--accent); border-color: var(--accent); color: #fff; }
  button.warn { border-color: rgba(245,158,11,0.6); color: var(--amber); }
  button.danger { border-color: rgba(239,68,68,0.6); color: var(--red); }
  button.active-mode { background: var(--accent); border-color: var(--accent); color: #fff; }
  .field {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 8px 0;
    border-bottom: 1px solid rgba(42,51,70,0.6);
  }
  .field:last-child { border-bottom: none; }
  .field label { font-size: 13px; }
  .field .hint { display: block; font-size: 11px; color: var(--muted); }
  input[type="range"] { width: 170px; }
  input[type="number"] {
    width: 90px;
    background: var(--bg);
    color: var(--text);
    border: 1px solid var(--border);
    border-radius: 6px;
    padding: 5px 8px;
  }
  .gpu-item {
    display: flex;
    justify-content: space-between;
    align-items: center;
    padding: 10px 12px;
    background: var(--panel-alt);
    border: 1px solid var(--border);
    border-radius: 8px;
    margin-bottom: 8px;
  }
  .gpu-meta { font-size: 12px; color: var(--muted); }
  .sched-wrap { overflow-x: auto; }
  .sched-grid {
    display: grid;
    grid-template-columns: 44px repeat(48, 1fr);
    gap: 2px;
    min-width: 720px;
    user-select: none;
  }
  .sched-hdr {
    font-size: 10px;
    color: var(--muted);
    text-align: center;
  }
  .sched-day {
    font-size: 11px;
    font-weight: 600;
    text-transform: uppercase;
    color: var(--muted);
    display: flex;
    align-items: center;
  }
  .slot {
    height: 18px;
    border-radius: 3px;
    background: #232b3a;
    cursor: pointer;
  }
  .slot.on { background: #2563eb; }
  .slot:hover { outline: 1px solid #93c5fd; }
  .status-line { font-size: 12px; color: var(--muted); margin-top: 8px; }
  .toast {
    position: fixed;
    bottom: 16px;
    right: 16px;
    padding: 10px 14px;
    border-radius: 8px;
    background: var(--panel-alt);
    border: 1px solid var(--accent);
    font-size: 13px;
    display: none;
  }
</style>
</head>
<body>
<header>
  <div>
    <h1>RayFlock Worker Tray</h1>
    <div class="subtitle" id="subtitle">Owner Local Policy ALWAYS overrides Manager</div>
  </div>
  <div class="btn-row">
    <span id="statusBadge" class="badge">Loading…</span>
    <button onclick="quickAction('/tray/api/resume', {mode:'active'})">Resume Active</button>
    <button class="warn" onclick="quickAction('/tray/api/drain')">Drain</button>
    <button class="danger" onclick="quickAction('/tray/api/pause')">Pause Now</button>
  </div>
</header>

<main>
  <div class="grid-2">
    <section class="card">
      <h2>Owner Scheduling Mode</h2>
      <div class="btn-row" id="modeButtons">
        <button data-mode="active" onclick="setMode('active')">Active</button>
        <button data-mode="idle_only" onclick="setMode('idle_only')">Idle-Only (Default)</button>
        <button data-mode="drain" onclick="setMode('drain')">Drain</button>
        <button data-mode="paused" onclick="setMode('paused')">Paused</button>
      </div>
      <div class="status-line" id="decisionLine">Decision: —</div>
      <div class="status-line" id="hostLine">Host: —</div>
      <div class="status-line" id="syncLine">Manager Sync: —</div>
    </section>

    <section class="card">
      <h2>Resource Guardrails &amp; Safety</h2>
      <div class="field">
        <div>
          <label for="vramSlider">VRAM Desktop Reserve: <strong id="vramVal">2048</strong> MB</label>
          <span class="hint">Reserved strictly for local desktop/compositor headroom</span>
        </div>
        <input id="vramSlider" type="range" min="0" max="16384" step="256" onchange="savePatch({vram_reserved_user_mb: Number(this.value)})" oninput="document.getElementById('vramVal').textContent=this.value" />
      </div>
      <div class="field">
        <div>
          <label for="cpuSlider">CPU Thread Limit: <strong id="cpuVal">Auto</strong></label>
          <span class="hint">0 = all logical cores</span>
        </div>
        <input id="cpuSlider" type="range" min="0" max="64" step="1" onchange="savePatch({cpu_thread_limit: Number(this.value)})" oninput="document.getElementById('cpuVal').textContent=(Number(this.value)===0?'Auto':this.value)" />
      </div>
      <div class="field">
        <div>
          <label for="idleInput">Idle-Only Threshold (sec)</label>
          <span class="hint">Mouse/keyboard activity yields active task in &lt;500ms (0-strike)</span>
        </div>
        <input id="idleInput" type="number" min="1" max="86400" onchange="savePatch({idle_threshold_sec: Number(this.value)})" />
      </div>
      <div class="field">
        <div>
          <label for="thermalSlider">Thermal Ceiling: <strong id="thermalVal">88</strong> &deg;C</label>
          <span class="hint">70W SwPowerCap stays green; HwThermalSlowdown or ceiling pauses</span>
        </div>
        <input id="thermalSlider" type="range" min="55" max="100" step="1" onchange="savePatch({thermal_limit_c: Number(this.value)})" oninput="document.getElementById('thermalVal').textContent=this.value" />
      </div>
      <div class="field">
        <div>
          <label for="batteryToggle">Pause on Laptop Battery</label>
          <span class="hint">Yields active work immediately when unplugged</span>
        </div>
        <input id="batteryToggle" type="checkbox" onchange="savePatch({pause_on_battery: this.checked})" />
      </div>
      <div class="field">
        <div>
          <label for="autoexecToggle">Allow Signed Autoexec Scripts</label>
          <span class="hint">Default OFF; requires BOTH local opt-in and Admin Ed25519 signature</span>
        </div>
        <input id="autoexecToggle" type="checkbox" onchange="savePatch({allow_autoexec: this.checked})" />
      </div>
    </section>
  </div>

  <section class="card">
    <h2>GPU Devices (Per-UUID Owner Toggle)</h2>
    <div id="gpuList"><div class="subtitle">No GPUs reported yet.</div></div>
  </section>

  <section class="card">
    <div style="display:flex;justify-content:space-between;align-items:center;flex-wrap:wrap;gap:8px;margin-bottom:10px;">
      <h2 style="margin:0;">7&times;24 Half-Hour Schedule Grid</h2>
      <div class="btn-row">
        <button onclick="applyPreset('all')">24/7 Allow</button>
        <button onclick="applyPreset('offhours')">Nights &amp; Weekends</button>
        <button onclick="applyPreset('none')">Block All</button>
      </div>
    </div>
    <div class="sched-wrap"><div class="sched-grid" id="schedGrid"></div></div>
  </section>
</main>

<div class="toast" id="toast"></div>

<script>
const DAYS = ["mon","tue","wed","thu","fri","sat","sun"];
const TOKEN = (() => {
  const params = new URLSearchParams(window.location.search);
  const tok = params.get("token") || "";
  if (tok && window.history && window.history.replaceState) {
    params.delete("token");
    const clean = window.location.pathname + (params.toString() ? "?" + params.toString() : "") + window.location.hash;
    window.history.replaceState(null, "", clean);
  }
  return tok;
})();
let currentState = null;

function authHeaders() {
  const h = {"Content-Type": "application/json"};
  if (TOKEN) h["X-RayFlock-Tray-Token"] = TOKEN;
  return h;
}

function showToast(msg) {
  const el = document.getElementById("toast");
  el.textContent = msg;
  el.style.display = "block";
  clearTimeout(el._t);
  el._t = setTimeout(() => { el.style.display = "none"; }, 2200);
}

async function fetchState() {
  const res = await fetch("/tray/api/state", {headers: authHeaders()});
  if (!res.ok) return;
  currentState = await res.json();
  renderState(currentState);
}

async function savePatch(patch) {
  const res = await fetch("/tray/api/policy", {
    method: "PUT",
    headers: authHeaders(),
    body: JSON.stringify(patch),
  });
  if (!res.ok) {
    showToast("Policy update failed");
    return;
  }
  showToast("Owner policy saved");
  await fetchState();
}

async function quickAction(path, body) {
  const res = await fetch(path, {
    method: "POST",
    headers: authHeaders(),
    body: body ? JSON.stringify(body) : "{}",
  });
  if (res.ok) showToast("Action applied");
  await fetchState();
}

function setMode(mode) { savePatch({mode}); }

function renderState(s) {
  const badge = document.getElementById("statusBadge");
  badge.textContent = (s.status || "unknown").toUpperCase() + " (" + s.active_tasks + " active)";
  badge.className = "badge " + (s.status === "ready" ? "ready" : (s.status === "draining" ? "draining" : (s.status === "maintenance" ? "error" : "paused")));

  document.getElementById("subtitle").textContent =
    (s.worker_id ? ("Worker: " + s.worker_id + " · ") : "") + "Owner Local Policy ALWAYS overrides Manager";
  document.getElementById("decisionLine").textContent = "Decision: " + (s.decision_reason || "—");
  document.getElementById("hostLine").textContent =
    "Host: " + s.host.os + "/" + s.host.arch + " · RAM " + s.host.system_ram_mb + " MB · Idle " + (s.host.idle_seconds < 0 ? "unavailable" : s.host.idle_seconds + "s") + " · Battery: " + (s.host.on_battery ? "Yes" : "AC") + " · UMA: " + s.host.uma_pressure;
  document.getElementById("syncLine").textContent =
    s.manager_sync.enabled
      ? ("Manager Sync: " + (s.manager_sync.synced ? "Synced" : ("Pending/Err: " + (s.manager_sync.last_error || "none"))))
      : "Manager Sync: Local standalone mode";

  const p = s.policy;
  document.querySelectorAll("#modeButtons button").forEach(btn => {
    btn.classList.toggle("active-mode", btn.dataset.mode === p.mode);
  });
  document.getElementById("vramSlider").value = p.vram_reserved_user_mb;
  document.getElementById("vramVal").textContent = p.vram_reserved_user_mb;
  const cpuMax = Math.max(s.host.cpu_cores || 16, p.cpu_thread_limit || 0, 1);
  document.getElementById("cpuSlider").max = cpuMax;
  document.getElementById("cpuSlider").value = p.cpu_thread_limit;
  document.getElementById("cpuVal").textContent = p.cpu_thread_limit === 0 ? "Auto" : p.cpu_thread_limit;
  document.getElementById("idleInput").value = p.idle_threshold_sec;
  document.getElementById("thermalSlider").value = Math.round(p.thermal_limit_c);
  document.getElementById("thermalVal").textContent = Math.round(p.thermal_limit_c);
  document.getElementById("batteryToggle").checked = !!p.pause_on_battery;
  document.getElementById("autoexecToggle").checked = !!p.allow_autoexec;

  renderGPUs(s.gpus || [], p.gpu_enabled || {});
  renderSchedule(p.schedule_grid || {});
}

function renderGPUs(gpus, gpuMap) {
  const wrap = document.getElementById("gpuList");
  if (!gpus.length) {
    wrap.innerHTML = '<div class="subtitle">No GPUs detected on host.</div>';
    return;
  }
  wrap.innerHTML = "";
  for (const g of gpus) {
    const enabled = (g.uuid in gpuMap) ? !!gpuMap[g.uuid] : !!g.enabled;
    const item = document.createElement("div");
    item.className = "gpu-item";
    const info = document.createElement("div");
    const capNote = g.sw_power_cap_active ? " · 70W SwPowerCap OK" : "";
    const thermNote = g.hw_thermal_slowdown ? " · HW THERMAL" : "";
    info.innerHTML =
      "<strong>" + escapeHTML(g.name) + "</strong>" +
      '<div class="gpu-meta">' + escapeHTML(g.uuid) + " · " + escapeHTML(g.backend) +
      " · VRAM " + g.free_vram_mb + "/" + g.total_vram_mb + " MB · " + Math.round(g.temperature_c || 0) + "&deg;C" +
      capNote + thermNote + "</div>";
    const cb = document.createElement("input");
    cb.type = "checkbox";
    cb.checked = enabled;
    cb.onchange = () => {
      const patch = {gpu_enabled: {}};
      patch.gpu_enabled[g.uuid] = cb.checked;
      savePatch(patch);
    };
    item.appendChild(info);
    item.appendChild(cb);
    wrap.appendChild(item);
  }
}

function renderSchedule(grid) {
  const el = document.getElementById("schedGrid");
  el.innerHTML = "";
  const corner = document.createElement("div");
  el.appendChild(corner);
  for (let i = 0; i < 48; i++) {
    const hdr = document.createElement("div");
    hdr.className = "sched-hdr";
    hdr.textContent = (i % 4 === 0) ? String(i / 2).padStart(2, "0") : "";
    el.appendChild(hdr);
  }
  for (const day of DAYS) {
    const lbl = document.createElement("div");
    lbl.className = "sched-day";
    lbl.textContent = day;
    el.appendChild(lbl);
    const slots = grid[day] || new Array(48).fill(true);
    for (let i = 0; i < 48; i++) {
      const cell = document.createElement("div");
      cell.className = "slot" + (slots[i] ? " on" : "");
      cell.title = day.toUpperCase() + " " + String(Math.floor(i/2)).padStart(2,"0") + ":" + (i%2===0?"00":"30");
      cell.onclick = () => {
        const nextGrid = JSON.parse(JSON.stringify(currentState.policy.schedule_grid));
        nextGrid[day][i] = !nextGrid[day][i];
        savePatch({schedule_grid: nextGrid});
      };
      el.appendChild(cell);
    }
  }
}

function applyPreset(kind) {
  const grid = {};
  for (const day of DAYS) {
    const slots = new Array(48).fill(false);
    for (let i = 0; i < 48; i++) {
      if (kind === "all") slots[i] = true;
      else if (kind === "offhours") {
        const isWeekend = (day === "sat" || day === "sun");
        const hour = i / 2;
        slots[i] = isWeekend || hour < 8 || hour >= 19;
      }
    }
    grid[day] = slots;
  }
  savePatch({schedule_grid: grid});
}

function escapeHTML(str) {
  return String(str || "").replace(/[&<>"']/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]));
}

fetchState();
setInterval(fetchState, 2000);
</script>
</body>
</html>
`
