// SPDX-License-Identifier: Apache-2.0
/**
 * RayFlock Web Monitor End-to-End Verification Suite
 *
 * Boots a real compiled `rayflock manager` + real `rayflock worker --mock`
 * subprocess pair on loopback HTTP/WS and exercises the exact SPA, REST,
 * WebSocket, and 36-byte big-endian RFVF flows used by web/src/lib/api.ts
 * and web/src/lib/rfvf.ts.
 *
 * Run:
 *   node --test web/e2e/monitor.e2e.mjs
 */

import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { after, before, describe, test } from 'node:test';
import { fileURLToPath } from 'node:url';
import zlib from 'node:zlib';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const REPO_ROOT = path.resolve(__dirname, '..', '..');

// --- Exact 36-byte RFVF / 52-byte RFVT big-endian parser & monotonic filter ---
const RFVF_MAGIC_BYTES = [0x52, 0x46, 0x56, 0x46];
const RFVT_MAGIC_BYTES = [0x52, 0x46, 0x56, 0x54];
const RFVF_VERSION = 0x01;
const RFVF_HEADER_SIZE = 36;
const RFVT_HEADER_SIZE = 52;
const RFVF_CODEC_NAMES = {
  0x01: 'WebP_SDR8',
  0x02: 'RGBA8_RAW',
  0x03: 'RGBA16F_ZSTD',
  0x04: 'PNG_SDR8',
};

function parseRFVFFrame(input) {
  const bytes =
    input instanceof ArrayBuffer
      ? new Uint8Array(input)
      : new Uint8Array(input.buffer, input.byteOffset, input.byteLength);
  assert.ok(bytes.byteLength >= RFVF_HEADER_SIZE, `short RFVF frame: ${bytes.byteLength}`);
  const isTile = RFVT_MAGIC_BYTES.every((b, i) => bytes[i] === b);
  if (!isTile) {
    for (let i = 0; i < 4; i++) {
      assert.equal(bytes[i], RFVF_MAGIC_BYTES[i], `bad RFVF magic byte[${i}]`);
    }
  }
  const headerSize = isTile ? RFVT_HEADER_SIZE : RFVF_HEADER_SIZE;
  assert.ok(bytes.byteLength >= headerSize, `short frame header: ${bytes.byteLength} < ${headerSize}`);
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const version = view.getUint8(4);
  assert.equal(version, RFVF_VERSION, `unexpected RFVF version ${version}`);
  const codec = view.getUint8(5);
  assert.ok(Object.hasOwn(RFVF_CODEC_NAMES, codec), `unsupported RFVF codec 0x${codec.toString(16)}`);
  const rawFlags = view.getUint8(6);
  assert.ok(rawFlags <= 0x0f, 'unknown RFVF flags');
  assert.equal(view.getUint8(7), 0, 'nonzero reserved byte');
  return {
    version,
    codec,
    codecName: RFVF_CODEC_NAMES[codec],
    flags: {
      raw: rawFlags,
      isFinal: (rawFlags & (1 << 0)) !== 0,
      isDenoised: (rawFlags & (1 << 1)) !== 0,
      hasAlpha: (rawFlags & (1 << 2)) !== 0,
      isDisplayReferred: (rawFlags & (1 << 3)) !== 0,
    },
    reserved: view.getUint8(7),
    epoch: view.getUint32(8, false),
    rev: view.getBigUint64(12, false),
    samplesDone: view.getUint32(20, false),
    samplesTarget: view.getUint32(24, false),
    width: view.getUint16(28, false),
    height: view.getUint16(30, false),
    elapsedMs: view.getUint32(32, false),
    payload: bytes.slice(headerSize),
  };
}

function shouldAcceptFrame(currentEpoch, currentRev, incoming, currentSamplesDone) {
  if (incoming.epoch < currentEpoch) return false;
  if (incoming.epoch > currentEpoch) return true;
  if (incoming.rev < currentRev) return false;
  if (incoming.rev > currentRev) return true;
  if (
    currentSamplesDone !== undefined &&
    incoming.samplesDone !== undefined &&
    incoming.samplesDone < currentSamplesDone
  ) {
    return false;
  }
  return true;
}

// --- 7x48 schedule grid helper mirroring web/src/lib/schedule.ts ---
const SCHEDULE_DAYS = ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'];
const SLOTS_PER_DAY = 48;

function makeScheduleGrid(preset) {
  const grid = {};
  for (const day of SCHEDULE_DAYS) {
    grid[day] = Array.from({ length: SLOTS_PER_DAY }, () => true);
  }
  if (preset === 'nights_weekends') {
    for (const day of ['mon', 'tue', 'wed', 'thu', 'fri']) {
      for (let s = 16; s < 38; s++) {
        grid[day][s] = false;
      }
    }
  }
  return grid;
}

// --- Minimal POSIX tar parser for diagnostics bundle verification ---
function parseTarEntries(tarBuf) {
  const entries = new Map();
  let offset = 0;
  while (offset + 512 <= tarBuf.length) {
    const header = tarBuf.subarray(offset, offset + 512);
    if (header.every((b) => b === 0)) break;
    const rawName = header.subarray(0, 100).toString('utf8');
    const name = rawName.replace(/\0.*$/, '');
    const sizeOctal = header.subarray(124, 136).toString('utf8').replace(/\0.*$/, '').trim();
    const size = parseInt(sizeOctal || '0', 8);
    offset += 512;
    const body = tarBuf.subarray(offset, offset + size);
    entries.set(name, body.toString('utf8'));
    offset += Math.ceil(size / 512) * 512;
  }
  return entries;
}

function getFreePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.unref();
    srv.on('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address();
      const port = typeof addr === 'object' && addr ? addr.port : 0;
      srv.close(() => resolve(port));
    });
  });
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function waitFor(fn, timeoutMs, label) {
  const deadline = Date.now() + timeoutMs;
  let lastErr;
  while (Date.now() < deadline) {
    try {
      const res = await fn();
      if (res) return res;
    } catch (err) {
      lastErr = err;
    }
    await sleep(50);
  }
  throw new Error(`Timed out waiting for ${label}${lastErr ? `: ${lastErr.message}` : ''}`);
}

function stripXmlns(text) {
  return text
    .replaceAll("xmlns='http://www.w3.org/2000/svg'", '')
    .replaceAll('xmlns="http://www.w3.org/2000/svg"', '');
}

async function stopChild(proc) {
  if (!proc || proc.exitCode !== null) return;
  proc.kill('SIGTERM');
  const exited = await Promise.race([
    new Promise((resolve) => proc.once('exit', () => resolve(true))),
    sleep(3000).then(() => false),
  ]);
  if (!exited && proc.exitCode === null) {
    proc.kill('SIGKILL');
    await new Promise((resolve) => proc.once('exit', () => resolve(true)));
  }
}

describe('RayFlock Web Monitor E2E (live Go Manager + Mock Worker)', () => {
  let tmpDir = '';
  let binPath = '';
  let managerProc = null;
  let workerProc = null;
  let baseUrl = '';
  let wsBaseUrl = '';
  let adminToken = '';
  let joinPIN = '';
  let managerStdout = '';
  let managerStderr = '';
  let workerLogs = '';

  const WORKER_ID = 'wrk-e2e-blackwell';

  async function apiFetch(urlPath, opts = {}) {
    const headers = new Headers(opts.headers || {});
    if (!headers.has('Authorization') && adminToken) {
      headers.set('Authorization', `Bearer ${adminToken}`);
    }
    if (opts.body && typeof opts.body === 'string' && !headers.has('Content-Type')) {
      headers.set('Content-Type', 'application/json');
    }
    return fetch(`${baseUrl}${urlPath}`, { ...opts, headers });
  }

  async function uploadManifestBlob(payloadStr) {
    const buf = Buffer.from(payloadStr, 'utf8');
    const sha = crypto.createHash('sha256').update(buf).digest('hex');
    const resp = await apiFetch(`/api/v1/cas/blobs/${sha}`, {
      method: 'PUT',
      headers: {
        'Content-Type': 'application/json',
        'X-RayFlock-Uncompressed-Size': String(buf.length),
      },
      body: buf,
    });
    assert.equal(resp.status, 201, `CAS upload for ${sha} failed: HTTP ${resp.status}`);
    return sha;
  }

  before(async () => {
    tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'rayflock-web-e2e-'));
    if (process.env.RAYFLOCK_BIN && fs.existsSync(process.env.RAYFLOCK_BIN)) {
      binPath = process.env.RAYFLOCK_BIN;
    } else {
      binPath = path.join(tmpDir, 'rayflock');
      // Compile the real RayFlock CLI binary with embedded web/dist SPA assets.
      execFileSync('go', ['build', '-o', binPath, './cmd/rayflock'], {
        cwd: REPO_ROOT,
        env: { ...process.env, CGO_ENABLED: '0' },
        stdio: 'pipe',
      });
    }

    const port = await getFreePort();
    const listenAddr = `127.0.0.1:${port}`;
    baseUrl = `http://${listenAddr}`;
    wsBaseUrl = `ws://${listenAddr}`;

    managerProc = spawn(
      binPath,
      [
        'manager',
        '--listen',
        listenAddr,
        '--data-dir',
        path.join(tmpDir, 'manager-data'),
        '--insecure-http',
        '--mdns=false',
      ],
      { cwd: REPO_ROOT, stdio: ['ignore', 'pipe', 'pipe'] },
    );
    managerProc.stdout.setEncoding('utf8');
    managerProc.stderr.setEncoding('utf8');
    managerProc.stdout.on('data', (chunk) => {
      managerStdout += chunk;
      const tokMatch = managerStdout.match(/Admin Token:\s+(rf_adm_\S+)/);
      if (tokMatch) adminToken = tokMatch[1].trim();
      const pinMatch = managerStdout.match(/6-Digit JoinPIN:\s+([0-9]{6})/);
      if (pinMatch) joinPIN = pinMatch[1].trim();
    });
    managerProc.stderr.on('data', (chunk) => {
      managerStderr += chunk;
    });

    await waitFor(
      async () => {
        if (managerProc.exitCode !== null) {
          throw new Error(`manager exited early (${managerProc.exitCode}): ${managerStderr}`);
        }
        if (!adminToken) return false;
        const resp = await fetch(`${baseUrl}/api/v1/health`);
        if (resp.status !== 200) return false;
        const body = await resp.json();
        return body.status === 'ok';
      },
      15000,
      'live rayflock manager startup',
    );

    // Mint a single-use worker pairing PIN via POST /api/v1/tokens (identical to AdminView.tsx).
    const mintResp = await apiFetch('/api/v1/tokens', {
      method: 'POST',
      body: JSON.stringify({
        role: 'join',
        subject_id: 'e2e-worker-pairing',
        with_pin: true,
        ttl_seconds: 600,
      }),
    });
    assert.equal(mintResp.status, 201, `POST /api/v1/tokens (join) failed: HTTP ${mintResp.status}`);
    const minted = await mintResp.json();
    assert.ok(minted.pin && minted.pin.length === 6, `expected 6-digit pin, got ${JSON.stringify(minted)}`);
    joinPIN = minted.pin;

    // Boot a real RayFlock Worker connecting via 6-digit PIN + WS /api/v1/ws/worker.
    workerProc = spawn(
      binPath,
      [
        'worker',
        '--manager',
        baseUrl,
        '--pin',
        joinPIN,
        '--worker-id',
        WORKER_ID,
        '--mock',
        '--mock-profile',
        'blackwell',
        '--idle-only=false',
        '--data-dir',
        path.join(tmpDir, 'worker-data'),
        '--cache-dir',
        path.join(tmpDir, 'worker-cache'),
      ],
      { cwd: REPO_ROOT, stdio: ['ignore', 'pipe', 'pipe'] },
    );
    workerProc.stdout.setEncoding('utf8');
    workerProc.stderr.setEncoding('utf8');
    workerProc.stdout.on('data', (c) => {
      workerLogs += c;
    });
    workerProc.stderr.on('data', (c) => {
      workerLogs += c;
    });

    await waitFor(
      async () => {
        if (workerProc.exitCode !== null) {
          throw new Error(`worker exited early (${workerProc.exitCode}): ${workerLogs}`);
        }
        const resp = await apiFetch('/api/v1/nodes');
        if (resp.status !== 200) return false;
        const nodes = await resp.json();
        return nodes.find((n) => n.worker_id === WORKER_ID && n.status === 'ready');
      },
      15000,
      'worker registration on /api/v1/nodes',
    );
  });

  after(async () => {
    await stopChild(workerProc);
    await stopChild(managerProc);
    if (tmpDir) {
      fs.rmSync(tmpDir, { recursive: true, force: true });
    }
  });

  test('embedded SPA /, zero external CDN links, JS/CSS assets, and SPA fallback routes', async () => {
    const rootResp = await fetch(`${baseUrl}/`);
    assert.equal(rootResp.status, 200);
    assert.match(rootResp.headers.get('content-type') || '', /text\/html/i);
    assert.equal(rootResp.headers.get('x-frame-options'), 'DENY');
    assert.equal(rootResp.headers.get('x-content-type-options'), 'nosniff');
    assert.match(rootResp.headers.get('content-security-policy') || '', /default-src 'self'/);

    const html = await rootResp.text();
    assert.ok(html.includes('<div id="root"></div>'), 'SPA index.html missing #root mount');

    // Enforce zero external CDN links in index.html.
    const cleanHtml = stripXmlns(html);
    for (const forbidden of [
      'https://',
      'http://',
      'fonts.googleapis.com',
      'unpkg.com',
      'jsdelivr.net',
      'cdnjs.cloudflare.com',
    ]) {
      assert.ok(!cleanHtml.includes(forbidden), `SPA HTML contains forbidden external URL: ${forbidden}`);
    }

    // Verify all referenced JS and CSS assets return 200 OK with zero external CDN links.
    const assetMatches = [...html.matchAll(/(?:src|href)="(\/assets\/[^"]+)"/g)].map((m) => m[1]);
    assert.ok(assetMatches.length >= 2, `expected JS + CSS assets in index.html, got ${assetMatches}`);
    let sawJS = false;
    let sawCSS = false;
    for (const assetPath of assetMatches) {
      const aResp = await fetch(`${baseUrl}${assetPath}`);
      assert.equal(aResp.status, 200, `asset ${assetPath} failed to load`);
      const text = await aResp.text();
      assert.ok(text.length > 100, `asset ${assetPath} unexpectedly empty`);
      if (assetPath.endsWith('.js')) {
        sawJS = true;
        assert.match(aResp.headers.get('content-type') || '', /javascript/i);
      }
      if (assetPath.endsWith('.css')) {
        sawCSS = true;
        assert.match(aResp.headers.get('content-type') || '', /text\/css/i);
      }
      for (const cdn of ['fonts.googleapis.com', 'unpkg.com', 'jsdelivr.net', 'cdnjs.cloudflare.com']) {
        assert.ok(!text.includes(cdn), `asset ${assetPath} references external CDN ${cdn}`);
      }
    }
    assert.ok(sawJS && sawCSS, 'expected both JS and CSS assets to be served from /assets/');

    // Verify SPA client-side fallback routes return 200 OK with the SPA shell.
    for (const route of ['/nodes', '/jobs', '/live', '/admin']) {
      const rResp = await fetch(`${baseUrl}${route}`);
      assert.equal(rResp.status, 200, `SPA route ${route} did not return 200`);
      const rHtml = await rResp.text();
      assert.ok(rHtml.includes('<div id="root"></div>'), `SPA route ${route} missing #root`);
    }

    // Verify unknown /api/* path returns JSON 404 (never SPA HTML).
    const missingApi = await fetch(`${baseUrl}/api/v1/does-not-exist`);
    assert.equal(missingApi.status, 404);
    assert.match(missingApi.headers.get('content-type') || '', /application\/json/i);
  });

  test('/api/v1/nodes listing and PUT /api/v1/nodes/{id}/policy 7x24 schedule grid update', async () => {
    const listResp = await apiFetch('/api/v1/nodes');
    assert.equal(listResp.status, 200);
    const nodes = await listResp.json();
    const wk = nodes.find((n) => n.worker_id === WORKER_ID);
    assert.ok(wk, `expected ${WORKER_ID} in /api/v1/nodes`);
    assert.equal(wk.status, 'ready');
    assert.ok(wk.gpu_devices.length >= 1, 'expected Blackwell GPU info');
    assert.equal(wk.gpu_devices[0].sw_power_cap_active, true);
    assert.equal(wk.gpu_devices[0].power_limit_w, 70);

    const grid = makeScheduleGrid('nights_weekends');
    const policyPayload = {
      schedule_grid: grid,
      local_override_mode: 'idle_only',
      vram_reserved_user_mb: 4096,
      cpu_thread_limit: 16,
      allow_autoexec: false,
    };
    const putResp = await apiFetch(`/api/v1/nodes/${encodeURIComponent(WORKER_ID)}/policy`, {
      method: 'PUT',
      body: JSON.stringify(policyPayload),
    });
    assert.equal(putResp.status, 200);
    const updated = await putResp.json();
    assert.equal(updated.local_override_mode, 'idle_only');
    assert.equal(updated.vram_reserved_user_mb, 4096);
    assert.equal(updated.cpu_thread_limit, 16);
    assert.equal(updated.allow_autoexec, false);
    for (const day of SCHEDULE_DAYS) {
      assert.equal(updated.schedule_grid[day].length, 48, `schedule_grid.${day} must have 48 slots`);
    }
    assert.equal(updated.schedule_grid.mon[0], true);
    assert.equal(updated.schedule_grid.mon[16], false);
    assert.equal(updated.schedule_grid.fri[37], false);
    assert.equal(updated.schedule_grid.sat[20], true);

    // Restore worker to its original active mode (--idle-only=false reports force_active on heartbeat).
    const restoredOverride = wk.local_override_mode || 'force_active';
    const restoreResp = await apiFetch(`/api/v1/nodes/${encodeURIComponent(WORKER_ID)}/policy`, {
      method: 'PUT',
      body: JSON.stringify({
        status: 'ready',
        schedule_grid: makeScheduleGrid('always'),
        local_override_mode: restoredOverride,
        vram_reserved_user_mb: 2048,
      }),
    });
    assert.equal(restoreResp.status, 200);
    await waitFor(
      async () => {
        const r = await apiFetch('/api/v1/nodes');
        if (r.status !== 200) return false;
        const list = await r.json();
        const cur = list.find((n) => n.worker_id === WORKER_ID);
        return cur && cur.status === 'ready' && cur.local_override_mode === restoredOverride;
      },
      5000,
      'worker restored to ready after policy update',
    );
  });

  test('/api/v1/jobs submit/pause/resume/cancel + WS /api/v1/ws/events live delivery', async () => {
    const receivedEvents = [];
    const evWs = new WebSocket(`${wsBaseUrl}/api/v1/ws/events?token=${encodeURIComponent(adminToken)}`);

    await new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('events WS open timeout')), 5000);
      evWs.addEventListener('open', () => {
        clearTimeout(timer);
        resolve();
      });
      evWs.addEventListener('error', (e) => {
        clearTimeout(timer);
        reject(new Error(`events WS error: ${e.message || e.type}`));
      });
    });

    evWs.addEventListener('message', (ev) => {
      if (typeof ev.data === 'string') {
        try {
          receivedEvents.push(JSON.parse(ev.data));
        } catch {
          // ignore non-JSON
        }
      }
    });

    try {
      const blendBytes = 'BLENDER-v503RAYFLOCK_E2E_JOB_SCENE';
      const blendHash = await uploadManifestBlob(blendBytes);
      const manifestHash = await uploadManifestBlob(
        JSON.stringify({
          schema_version: 1,
          main_blend_path: 'e2e_job.blend',
          blender_version: '5.3.1',
          entries: [
            {
              virtual_path: 'e2e_job.blend',
              sha256: blendHash,
              size_bytes: Buffer.byteLength(blendBytes),
              category: 'blend',
            },
          ],
        }),
      );
      // Request min_vram_mb=32768 (> 22528 MB worker budget) so the job deterministically
      // remains QUEUED throughout submit -> pause -> resume -> cancel lifecycle transitions.
      const createResp = await apiFetch('/api/v1/jobs', {
        method: 'POST',
        body: JSON.stringify({
          name: 'e2e-lifecycle-job',
          mode: 'STILL_SINGLE',
          engine: 'CYCLES',
          fidelity_tier: 'VISUAL',
          finalizer_profile: 'NATIVE',
          priority: 50,
          blender_version: '5.3.1',
          manifest_hash: manifestHash,
          min_vram_mb: 32768,
          spec: {
            frame_start: 1,
            frame_end: 1,
            frame_step: 1,
            resolution_x: 1280,
            resolution_y: 720,
            samples: 64,
            output_format: 'PNG',
            denoise_policy: 'UNIFIED_OIDN',
          },
        }),
      });
      assert.equal(createResp.status, 201);
      const createdJob = await createResp.json();
      assert.ok(createdJob.job_id);
      assert.equal(createdJob.state, 'QUEUED');

      const pauseResp = await apiFetch(`/api/v1/jobs/${encodeURIComponent(createdJob.job_id)}/pause`, {
        method: 'POST',
        body: JSON.stringify({ mode: 'GRACEFUL' }),
      });
      assert.equal(pauseResp.status, 200);
      const pausedJob = await pauseResp.json();
      assert.equal(pausedJob.state, 'PAUSED');

      const resumeResp = await apiFetch(`/api/v1/jobs/${encodeURIComponent(createdJob.job_id)}/resume`, {
        method: 'POST',
      });
      assert.equal(resumeResp.status, 200);
      const resumedJob = await resumeResp.json();
      assert.ok(
        resumedJob.state === 'QUEUED' || resumedJob.state === 'RUNNING',
        `unexpected resumed state: ${resumedJob.state}`,
      );

      const cancelResp = await apiFetch(`/api/v1/jobs/${encodeURIComponent(createdJob.job_id)}`, {
        method: 'DELETE',
      });
      assert.equal(cancelResp.status, 200);
      const canceledJob = await cancelResp.json();
      assert.equal(canceledJob.state, 'CANCELED');

      // Verify live WebSocket delivered lifecycle AuditEvents for this job_id.
      await waitFor(
        () => {
          const types = new Set(
            receivedEvents
              .filter((e) => e.entity_id === createdJob.job_id)
              .map((e) => e.event_type),
          );
          return (
            types.has('job_submitted') &&
            types.has('job_paused') &&
            types.has('job_resumed') &&
            types.has('job_canceled')
          );
        },
        5000,
        'WS /api/v1/ws/events job lifecycle events',
      );
    } finally {
      evWs.close();
    }
  });

  test('WS /api/v1/ws/sessions/{id} binary 36B RFVF frame decoding and stale-rev drop', async () => {
    const sessBlendBytes = 'BLENDER-v503RAYFLOCK_E2E_SESSION_SCENE';
    const sessBlendHash = await uploadManifestBlob(sessBlendBytes);
    const manifestHash = await uploadManifestBlob(
      JSON.stringify({
        schema_version: 1,
        main_blend_path: 'e2e_session.blend',
        blender_version: '5.3.1',
        entries: [
          {
            virtual_path: 'e2e_session.blend',
            sha256: sessBlendHash,
            size_bytes: Buffer.byteLength(sessBlendBytes),
            category: 'blend',
          },
        ],
      }),
    );
    let sessResp;
    await waitFor(
      async () => {
        sessResp = await apiFetch('/api/v1/sessions', {
          method: 'POST',
          body: JSON.stringify({
            name: 'e2e-live-viewport',
            manifest_hash: manifestHash,
            blender_version: '5.3.1',
            engine: 'CYCLES',
            preferred_worker: WORKER_ID,
            resolution_x: 640,
            resolution_y: 360,
          }),
        });
        return sessResp.status === 201;
      },
      5000,
      'POST /api/v1/sessions after worker policy convergence',
    );
    assert.equal(sessResp.status, 201);
    const sess = await sessResp.json();
    assert.ok(sess.session_id);
    assert.equal(sess.assigned_worker_id, WORKER_ID);

    // Wait briefly for MockWorkerAgent to transition the warm session to WARM.
    await waitFor(
      async () => {
        const r = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sess.session_id)}`);
        if (r.status !== 200) return false;
        const cur = await r.json();
        return cur.state === 'WARM' || cur.state === 'RENDERING';
      },
      5000,
      'warm session WARM state',
    );

    const ws = new WebSocket(
      `${wsBaseUrl}/api/v1/ws/sessions/${encodeURIComponent(sess.session_id)}?token=${encodeURIComponent(adminToken)}`,
    );
    ws.binaryType = 'arraybuffer';

    const acceptedFrames = [];
    const droppedFrames = [];
    let currentEpoch = 0;
    let currentRev = 0n;
    let currentSamplesDone = 0;

    await new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('session WS open timeout')), 5000);
      ws.addEventListener('open', () => {
        clearTimeout(timer);
        resolve();
      });
      ws.addEventListener('error', (e) => {
        clearTimeout(timer);
        reject(new Error(`session WS error: ${e.message || e.type}`));
      });
    });

    ws.addEventListener('message', async (ev) => {
      let buf = null;
      if (ev.data instanceof ArrayBuffer) {
        buf = ev.data;
      } else if (ev.data instanceof Blob) {
        buf = await ev.data.arrayBuffer();
      } else {
        return;
      }
      const frame = parseRFVFFrame(buf);
      if (shouldAcceptFrame(currentEpoch, currentRev, frame, currentSamplesDone)) {
        if (frame.epoch !== currentEpoch || frame.rev !== currentRev) {
          currentEpoch = frame.epoch;
          currentRev = frame.rev;
          currentSamplesDone = frame.samplesDone;
        } else {
          currentSamplesDone = Math.max(currentSamplesDone, frame.samplesDone);
        }
        acceptedFrames.push(frame);
      } else {
        droppedFrames.push(frame);
      }
    });

    try {
      // Send a burst of monotonic camera diffs (rev 1..5), followed by a stale diff (rev 2).
      const identityMat = [1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1];
      for (const rev of [1, 2, 3, 4, 5]) {
        ws.send(
          JSON.stringify({
            session_id: sess.session_id,
            epoch: 1,
            rev,
            class: 'HOT',
            camera: {
              name: 'Camera',
              matrix_world: identityMat,
              lens_mm: 50 + rev,
              sensor_width: 36,
              clip_start: 0.1,
              clip_end: 1000,
              is_ortho: false,
            },
          }),
        );
      }
      // Out-of-order stale diff rev=2 must be rejected and must never regress final viewport rev.
      ws.send(
        JSON.stringify({
          session_id: sess.session_id,
          epoch: 1,
          rev: 2,
          class: 'HOT',
        }),
      );

      const finalFrame = await waitFor(
        () => acceptedFrames.find((f) => f.epoch === 1 && f.rev === 5n && f.flags.isFinal),
        8000,
        'final 36B RFVF binary frame for rev=5',
      );

      assert.equal(finalFrame.epoch, 1);
      assert.equal(finalFrame.rev, 5n);
      assert.equal(finalFrame.width, 640);
      assert.equal(finalFrame.height, 360);
      assert.equal(finalFrame.flags.isFinal, true);
      assert.ok(finalFrame.samplesDone > 0 && finalFrame.samplesDone <= finalFrame.samplesTarget);
      assert.ok(finalFrame.payload.byteLength > 16, 'expected non-empty image payload');
      if (finalFrame.codecName === 'PNG_SDR8') {
        assert.deepEqual(Array.from(finalFrame.payload.slice(0, 4)), [0x89, 0x50, 0x4e, 0x47]);
      }

      // Verify no stale rev=2 frame arrived or superseded rev=5.
      assert.equal(currentEpoch, 1);
      assert.equal(currentRev, 5n);

      // Verify client-side monotonic stale-rev guard drops older rev, older epoch, and sample regression.
      assert.equal(
        shouldAcceptFrame(currentEpoch, currentRev, { epoch: 1, rev: 2n, samplesDone: 64 }, currentSamplesDone),
        false,
        'stale rev=2 must be dropped',
      );
      assert.equal(
        shouldAcceptFrame(currentEpoch, currentRev, { epoch: 0, rev: 999n, samplesDone: 64 }, currentSamplesDone),
        false,
        'older epoch=0 must be dropped',
      );
      assert.equal(
        shouldAcceptFrame(
          currentEpoch,
          currentRev,
          { epoch: 1, rev: 5n, samplesDone: Math.max(0, currentSamplesDone - 1) },
          currentSamplesDone,
        ),
        false,
        'regressed samplesDone on same rev must be dropped',
      );
      assert.equal(
        shouldAcceptFrame(currentEpoch, currentRev, { epoch: 2, rev: 1n, samplesDone: 1 }, currentSamplesDone),
        true,
        'newer epoch=2 must be accepted even when rev resets to 1',
      );
    } finally {
      ws.close();
      const closeResp = await apiFetch(`/api/v1/sessions/${encodeURIComponent(sess.session_id)}`, {
        method: 'DELETE',
      });
      assert.equal(closeResp.status, 200);
    }
  });

  test('/api/v1/diagnostics/bundle download and zero-secret redaction', async () => {
    const resp = await apiFetch('/api/v1/diagnostics/bundle');
    assert.equal(resp.status, 200);
    assert.match(resp.headers.get('content-type') || '', /gzip/i);

    const gzBuf = Buffer.from(await resp.arrayBuffer());
    const tarBuf = zlib.gunzipSync(gzBuf);
    const entries = parseTarEntries(tarBuf);

    for (const expectedFile of [
      'summary.json',
      'workers.json',
      'jobs.json',
      'audit_events.json',
      'runtime.json',
    ]) {
      assert.ok(entries.has(expectedFile), `diagnostics bundle missing ${expectedFile}`);
      assert.doesNotThrow(
        () => JSON.parse(entries.get(expectedFile)),
        `${expectedFile} must be valid JSON`,
      );
    }

    const summary = JSON.parse(entries.get('summary.json'));
    assert.equal(summary.redacted, true);
    assert.ok(summary.workers_total >= 1);

    for (const [name, text] of entries.entries()) {
      for (const secretPrefix of ['rf_adm_', 'rf_wrk_', 'rf_cli_', 'rf_join_', 'BEGIN PRIVATE KEY']) {
        assert.ok(!text.includes(secretPrefix), `diagnostics ${name} leaked ${secretPrefix}`);
      }
    }
  });
});
