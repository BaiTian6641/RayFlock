// SPDX-License-Identifier: Apache-2.0
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { errorMessage, api, connectSessionWS, type SessionWSConnection } from '../lib/api';
import { synthesizeDemoRFVFFrame } from '../lib/demoData';
import {
  parseRFVFFrame,
  RFVFCodec,
  RFVFParseError,
  shouldAcceptFrame,
  type RFVFFrame,
} from '../lib/rfvf';
import type {
  RenderEngine,
  SessionDiff,
  SessionEvent,
  WarmSession,
  WorkerRecord,
} from '../lib/types';
import { PlayIcon, PlusIcon } from './Icons';

interface LiveViewportViewProps {
  sessions: WarmSession[];
  workers: WorkerRecord[];
  initialSessionId: string | null;
  demoMode: boolean;
  onRefresh: () => Promise<void>;
}

interface ViewportHudState {
  epoch: number;
  rev: bigint;
  samplesDone: number;
  samplesTarget: number;
  width: number;
  height: number;
  elapsedMs: number;
  codecName: string;
  isFinal: boolean;
  isDenoised: boolean;
  hasAlpha: boolean;
  isDisplayReferred: boolean;
  framesAccepted: number;
  staleDropped: number;
  parseErrors: number;
  lastError: string | null;
}

interface DiffLogEntry {
  id: number;
  time: string;
  direction: 'TX' | 'RX' | 'DROP';
  summary: string;
}

const INITIAL_HUD: ViewportHudState = {
  epoch: 0,
  rev: 0n,
  samplesDone: 0,
  samplesTarget: 0,
  width: 0,
  height: 0,
  elapsedMs: 0,
  codecName: '—',
  isFinal: false,
  isDenoised: false,
  hasAlpha: false,
  isDisplayReferred: false,
  framesAccepted: 0,
  staleDropped: 0,
  parseErrors: 0,
  lastError: null,
};

/**
 * Builds a column-major 4x4 look-at camera transform matrix for declarative CameraPatch diffs.
 */
function buildOrbitMatrixWorld(yawDeg: number, pitchDeg: number, distance: number): number[] {
  const yaw = (yawDeg * Math.PI) / 180;
  const pitch = (pitchDeg * Math.PI) / 180;
  const cp = Math.cos(pitch);
  const eyeX = distance * cp * Math.sin(yaw);
  const eyeY = -distance * cp * Math.cos(yaw);
  const eyeZ = distance * Math.sin(pitch) + 0.4;

  // Forward vector from eye to origin (0, 0, 0.4)
  const fx = -eyeX;
  const fy = -eyeY;
  const fz = 0.4 - eyeZ;
  const fLen = Math.hypot(fx, fy, fz) || 1;
  const zx = -fx / fLen;
  const zy = -fy / fLen;
  const zz = -fz / fLen;

  // Right = up(0,0,1) x Z
  let rx = -zy;
  let ry = zx;
  let rz = 0;
  const rLen = Math.hypot(rx, ry, rz) || 1;
  rx /= rLen;
  ry /= rLen;
  rz /= rLen;

  // True Up = Z x R
  const ux = zy * rz - zz * ry;
  const uy = zz * rx - zx * rz;
  const uz = zx * ry - zy * rx;

  return [
    Number(rx.toFixed(5)), Number(ux.toFixed(5)), Number(zx.toFixed(5)), Number(eyeX.toFixed(5)),
    Number(ry.toFixed(5)), Number(uy.toFixed(5)), Number(zy.toFixed(5)), Number(eyeY.toFixed(5)),
    Number(rz.toFixed(5)), Number(uz.toFixed(5)), Number(zz.toFixed(5)), Number(eyeZ.toFixed(5)),
    0, 0, 0, 1,
  ];
}

export const LiveViewportView: React.FC<LiveViewportViewProps> = ({
  sessions,
  workers,
  initialSessionId,
  demoMode,
  onRefresh,
}) => {
  const activeSessions = useMemo(
    () => sessions.filter((s) => s.state !== 'CLOSED' && s.state !== 'EXPIRED'),
    [sessions],
  );

  const [actionError, setActionError] = useState<string | null>(null);
  const [selectedSessionId, setSelectedSessionId] = useState<string>(
    () => initialSessionId ?? activeSessions[0]?.session_id ?? '',
  );
  const [wsStatus, setWsStatus] = useState<'disconnected' | 'connecting' | 'connected' | 'loopback'>(
    'disconnected',
  );
  const [hud, setHud] = useState<ViewportHudState>(INITIAL_HUD);
  const [alphaChecker, setAlphaChecker] = useState(false);
  const [fitMode, setFitMode] = useState<'fit' | '1:1'>('fit');
  const [diffLog, setDiffLog] = useState<DiffLogEntry[]>([]);

  // Quick Diff Tester state (declarative allowlisted HOT patches only)
  const [yawDeg, setYawDeg] = useState(28);
  const [pitchDeg, setPitchDeg] = useState(16);
  const [distance, setDistance] = useState(4.2);
  const [lensMm, setLensMm] = useState(50);
  const [sensorWidth, setSensorWidth] = useState<36 | 72>(72);
  const [targetSamples, setTargetSamples] = useState(64);
  const [resPreset, setResPreset] = useState<'640x360' | '960x540' | '1280x720'>('640x360');
  const [denoise, setDenoise] = useState(true);
  const [worldStrength, setWorldStrength] = useState(1.0);
  const [keyEnergy, setKeyEnergy] = useState(120);

  // Provision session modal/inline state
  const [creatingSession, setCreatingSession] = useState(false);
  const [manifestHash, setManifestHash] = useState(
    demoMode ? '8d969eef6ecad3c29a3a629280e686cf0c3f5d5a86aff3ca12020c923adc6c92' : '',
  );
  const [newSessName, setNewSessName] = useState('Lookdev_Interactive_Session');
  const [newSessEngine, setNewSessEngine] = useState<RenderEngine>('CYCLES');
  const [newSessWorker, setNewSessWorker] = useState<string>('');

  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const wsConnRef = useRef<SessionWSConnection | null>(null);
  const monotonicRef = useRef<{ epoch: number; rev: bigint; samplesDone: number }>({
    epoch: 0,
    rev: 0n,
    samplesDone: 0,
  });
  const nextSendRevRef = useRef<number>(1);
  const drawSeqRef = useRef<number>(0);
  const tileDecodeSeqRef = useRef<Map<number, { epoch: number; rev: bigint; samplesDone: number; seq: number }>>(new Map());
  const logIdRef = useRef<number>(1);
  const loopbackTimersRef = useRef<number[]>([]);

  useEffect(() => {
    if (initialSessionId && sessions.some((s) => s.session_id === initialSessionId)) {
      setSelectedSessionId(initialSessionId);
    } else if (!selectedSessionId && activeSessions[0]) {
      setSelectedSessionId(activeSessions[0].session_id);
    }
  }, [initialSessionId, sessions, activeSessions, selectedSessionId]);

  const selectedSession = useMemo(
    () => sessions.find((s) => s.session_id === selectedSessionId) ?? null,
    [sessions, selectedSessionId],
  );

  const pushLog = useCallback((direction: DiffLogEntry['direction'], summary: string) => {
    const entry: DiffLogEntry = {
      id: logIdRef.current++,
      time: new Date().toLocaleTimeString([], { hour12: false }),
      direction,
      summary,
    };
    setDiffLog((prev) => [entry, ...prev].slice(0, 40));
  }, []);

  const clearLoopbackTimers = useCallback(() => {
    for (const id of loopbackTimersRef.current) {
      window.clearTimeout(id);
    }
    loopbackTimersRef.current = [];
  }, []);

  const drawFrameToCanvas = useCallback(async (frame: RFVFFrame) => {
    const revEpoch = frame.epoch;
    const revNum = frame.rev;
    const drawSeq = ++drawSeqRef.current;
    if (frame.tile) {
      const prevTile = tileDecodeSeqRef.current.get(frame.tile.tileId);
      if (
        prevTile &&
        prevTile.epoch === revEpoch &&
        prevTile.rev === revNum &&
        frame.samplesDone < prevTile.samplesDone
      ) {
        return;
      }
      tileDecodeSeqRef.current.set(frame.tile.tileId, {
        epoch: revEpoch,
        rev: revNum,
        samplesDone: frame.samplesDone,
        seq: drawSeq,
      });
    }
    const isStaleDraw = () => {
      const cur = monotonicRef.current;
      if (frame.tile) {
        if (revEpoch < cur.epoch || (revEpoch === cur.epoch && revNum < cur.rev)) {
          return true;
        }
        const latest = tileDecodeSeqRef.current.get(frame.tile.tileId);
        return !latest || latest.seq !== drawSeq;
      }
      return drawSeq !== drawSeqRef.current;
    };
    const canvas = canvasRef.current;
    if (!canvas) return;
    const ctx = canvas.getContext('2d');
    if (!ctx) return;

    const targetW = frame.tile ? frame.tile.canvasW : frame.width;
    const targetH = frame.tile ? frame.tile.canvasH : frame.height;
    const dstX = frame.tile ? frame.tile.x : 0;
    const dstY = frame.tile ? frame.tile.y : 0;

    if (frame.codec === RFVFCodec.RGBA8_RAW) {
      const expectedBytes = frame.width * frame.height * 4;
      if (frame.payload.byteLength < expectedBytes || frame.width === 0 || frame.height === 0) {
        setHud((prev) => ({
          ...prev,
          lastError: `RGBA8_RAW payload too short (${frame.payload.byteLength} < ${expectedBytes})`,
        }));
        return;
      }
      if (canvas.width !== targetW || canvas.height !== targetH) {
        canvas.width = targetW;
        canvas.height = targetH;
      }
      const clamped = new Uint8ClampedArray(expectedBytes);
      clamped.set(frame.payload.subarray(0, expectedBytes));
      ctx.putImageData(new ImageData(clamped, frame.width, frame.height), dstX, dstY);
      return;
    }

    if (frame.codec === RFVFCodec.WebP_SDR8 || frame.codec === RFVFCodec.PNG_SDR8) {
      const mime = frame.codec === RFVFCodec.WebP_SDR8 ? 'image/webp' : 'image/png';
      const copy = new Uint8Array(frame.payload.byteLength);
      copy.set(frame.payload);
      const blob = new Blob([copy], { type: mime });
      if (typeof createImageBitmap === 'function') {
        const bitmap = await createImageBitmap(blob);
        try {
          if (isStaleDraw()) {
            return;
          }
          if (canvas.width !== targetW || canvas.height !== targetH) {
            canvas.width = targetW;
            canvas.height = targetH;
          }
          if (!frame.tile) {
            ctx.clearRect(0, 0, canvas.width, canvas.height);
          }
          ctx.drawImage(bitmap, dstX, dstY);
        } finally {
          bitmap.close();
        }
      } else {
        const url = URL.createObjectURL(blob);
        try {
          const img = new Image();
          await new Promise<void>((resolve, reject) => {
            img.onload = () => resolve();
            img.onerror = () => reject(new Error('Image decode failed'));
            img.src = url;
          });
          if (isStaleDraw()) {
            return;
          }
          const finalW = frame.tile ? targetW : (img.naturalWidth || frame.width);
          const finalH = frame.tile ? targetH : (img.naturalHeight || frame.height);
          if (canvas.width !== finalW || canvas.height !== finalH) {
            canvas.width = finalW;
            canvas.height = finalH;
          }
          ctx.drawImage(img, dstX, dstY);
        } finally {
          URL.revokeObjectURL(url);
        }
      }
      return;
    }

    // RGBA16F_ZSTD: browser canvas cannot natively unpack zstd FP16 without decoder; preserve HUD
    setHud((prev) => ({
      ...prev,
      lastError: 'RGBA16F_ZSTD frame received (header tracked; request WebP_SDR8/RGBA8_RAW for canvas display)',
    }));
  }, []);

  /**
   * Authoritative RFVF binary frame ingestion pipeline with monotonic (epoch, rev) guard.
   */
  const handleIncomingBinaryFrame = useCallback(
    (buffer: ArrayBuffer) => {
      let frame: RFVFFrame;
      try {
        frame = parseRFVFFrame(buffer);
      } catch (err) {
        const msg = err instanceof RFVFParseError ? `${err.code}: ${err.message}` : String(err);
        setHud((prev) => ({
          ...prev,
          parseErrors: prev.parseErrors + 1,
          lastError: msg,
        }));
        pushLog('DROP', `Malformed RFVF packet (${msg})`);
        return;
      }

      const cur = monotonicRef.current;
      const accepted = frame.tile
        ? frame.epoch > cur.epoch || (frame.epoch === cur.epoch && frame.rev >= cur.rev)
        : shouldAcceptFrame(cur.epoch, cur.rev, frame, cur.samplesDone);
      if (!accepted) {
        setHud((prev) => ({
          ...prev,
          staleDropped: prev.staleDropped + 1,
        }));
        pushLog(
          'DROP',
          `Stale frame E${frame.epoch}·R${frame.rev.toString()} (${frame.samplesDone}spp) < E${cur.epoch}·R${cur.rev.toString()}`,
        );
        return;
      }

      if (frame.epoch > cur.epoch || (frame.epoch === cur.epoch && frame.rev > cur.rev)) {
        drawSeqRef.current += 1;
        tileDecodeSeqRef.current.clear();
      }
      monotonicRef.current = {
        epoch: frame.epoch,
        rev: frame.rev,
        samplesDone: frame.tile ? 0 : frame.samplesDone,
      };
      nextSendRevRef.current = Math.max(nextSendRevRef.current, Number(frame.rev) + 1);

      setHud((prev) => ({
        ...prev,
        epoch: frame.epoch,
        rev: frame.rev,
        samplesDone: frame.samplesDone,
        samplesTarget: frame.samplesTarget,
        width: frame.tile ? frame.tile.canvasW : frame.width,
        height: frame.tile ? frame.tile.canvasH : frame.height,
        elapsedMs: frame.elapsedMs,
        codecName: frame.codecName,
        isFinal: frame.flags.isFinal,
        isDenoised: frame.flags.isDenoised,
        hasAlpha: frame.flags.hasAlpha,
        isDisplayReferred: frame.flags.isDisplayReferred,
        framesAccepted: prev.framesAccepted + 1,
        lastError: null,
      }));

      void drawFrameToCanvas(frame).catch((err) => {
        setHud((prev) => ({
          ...prev,
          lastError: `Decode error: ${String(err)}`,
        }));
      });
    },
    [drawFrameToCanvas, pushLog],
  );

  // Schedule progressive local RFVF loopback frames (exercises real RFVF encoder/parser/canvas)
  const triggerLoopbackRender = useCallback(
    (
      epoch: number,
      rev: bigint,
      opts: {
        yaw: number;
        pitch: number;
        lens: number;
        samples: number;
        width: number;
        height: number;
        world: number;
        key: number;
        denoiseFlag: boolean;
      },
    ) => {
      clearLoopbackTimers();
      const stages = [
        Math.max(1, Math.round(opts.samples * 0.08)),
        Math.max(2, Math.round(opts.samples * 0.35)),
        opts.samples,
      ];
      stages.forEach((spp, idx) => {
        const delayMs = idx === 0 ? 45 : idx === 1 ? 190 : 420;
        const timerId = window.setTimeout(() => {
          const buf = synthesizeDemoRFVFFrame({
            epoch,
            rev,
            samplesDone: spp,
            samplesTarget: opts.samples,
            width: opts.width,
            height: opts.height,
            yawDeg: opts.yaw,
            pitchDeg: opts.pitch,
            lensMm: opts.lens,
            worldStrength: opts.world,
            keyEnergy: opts.key,
            denoise: opts.denoiseFlag && idx > 0,
            elapsedMs: delayMs + 42,
          });
          handleIncomingBinaryFrame(buf);
        }, delayMs);
        loopbackTimersRef.current.push(timerId);
      });
    },
    [clearLoopbackTimers, handleIncomingBinaryFrame],
  );

  // Connect or switch WebSocket / Loopback when selected session changes
  useEffect(() => {
    wsConnRef.current?.close();
    wsConnRef.current = null;
    clearLoopbackTimers();

    if (!selectedSession) {
      setWsStatus('disconnected');
      return;
    }

    monotonicRef.current = { epoch: 0, rev: 0n, samplesDone: 0 };
    nextSendRevRef.current = Math.max(1, (selectedSession.latest_rev || 0) + 1);
    setHud(INITIAL_HUD);

    if (demoMode) {
      setWsStatus('loopback');
      pushLog('RX', `Offline RFVF loopback ready for ${selectedSession.session_id}`);
      const [w, h] = resPreset.split('x').map(Number);
      triggerLoopbackRender(selectedSession.epoch || 1, BigInt(selectedSession.latest_rev || 1), {
        yaw: yawDeg,
        pitch: pitchDeg,
        lens: lensMm,
        samples: targetSamples,
        width: w,
        height: h,
        world: worldStrength,
        key: keyEnergy,
        denoiseFlag: denoise,
      });
      return () => clearLoopbackTimers();
    }

    setWsStatus('connecting');
    const conn = connectSessionWS(selectedSession.session_id, {
      onOpen: () => {
        setWsStatus('connected');
        setActionError(null);
        pushLog('RX', `WS connected: /api/v1/ws/sessions/${selectedSession.session_id}`);
      },
      onClose: () => {
        setWsStatus('disconnected');
        pushLog('RX', `WS closed (${selectedSession.session_id})`);
      },
      onError: () => {
        setActionError('Live session connection failed');
        setWsStatus('disconnected');
      },
      onBinaryFrame: handleIncomingBinaryFrame,
      onSessionEvent: (ev: SessionEvent) => {
        if (ev.epoch !== undefined && ev.rev !== undefined) {
          const evRev = BigInt(ev.rev);
          const cur = monotonicRef.current;
          if (ev.epoch > cur.epoch || (ev.epoch === cur.epoch && evRev > cur.rev)) {
            monotonicRef.current = { epoch: ev.epoch, rev: evRev, samplesDone: 0 };
            drawSeqRef.current += 1;
          }
          nextSendRevRef.current = Math.max(nextSendRevRef.current, ev.rev + 1);
        }
        pushLog(
          'RX',
          `Event ${ev.type}${ev.rev !== undefined ? ` R${ev.rev}` : ''}${ev.message ? ` · ${ev.message}` : ''}`,
        );
      },
    });
    wsConnRef.current = conn;

    return () => {
      conn.close();
      wsConnRef.current = null;
      clearLoopbackTimers();
    };
    // Intentionally re-bind only when session ID or demoMode changes
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedSession?.session_id, demoMode]);

  const sendCurrentDiff = useCallback(
    (overrides?: Partial<{ yaw: number; pitch: number; dist: number; lens: number; samples: number }>) => {
      if (!selectedSession) return;
      const yaw = overrides?.yaw ?? yawDeg;
      const pitch = overrides?.pitch ?? pitchDeg;
      const dist = overrides?.dist ?? distance;
      const lens = overrides?.lens ?? lensMm;
      const samples = overrides?.samples ?? targetSamples;
      const [w, h] = resPreset.split('x').map(Number);
      const epoch = Math.max(selectedSession.epoch || 1, monotonicRef.current.epoch || 1);
      const rev = Math.max(nextSendRevRef.current, Number(monotonicRef.current.rev) + 1);
      nextSendRevRef.current = rev + 1;
      monotonicRef.current = { epoch, rev: BigInt(rev), samplesDone: 0 };
      drawSeqRef.current += 1;

      const isCycles = selectedSession.engine === 'CYCLES';
      const diff: SessionDiff = {
        session_id: selectedSession.session_id,
        epoch,
        rev,
        class: 'HOT',
        camera: {
          matrix_world: buildOrbitMatrixWorld(yaw, pitch, dist),
          lens_mm: lens,
          sensor_width: sensorWidth,
          clip_start: 0.1,
          clip_end: 1000,
          is_ortho: false,
          follow_view3d: sensorWidth === 72,
        },
        world: { strength: worldStrength },
        samples,
        progressive: samples > 1,
        resolution_x: w,
        resolution_y: h,
        ...(isCycles ? { denoise } : {}),
      };

      pushLog('TX', `HOT Diff E${epoch}·R${rev} (yaw=${yaw}° lens=${lens}mm ${samples}spp)`);

      if (wsStatus === 'connected' && wsConnRef.current) {
        if (!wsConnRef.current.sendDiff(diff)) setActionError('Live session disconnected');
      } else if (demoMode) {
        triggerLoopbackRender(epoch, BigInt(rev), {
          yaw,
          pitch,
          lens,
          samples,
          width: w,
          height: h,
          world: worldStrength,
          key: keyEnergy,
          denoiseFlag: denoise,
        });
      } else {
        setActionError('Cannot send changes while the live session is disconnected');
      }
    },
    [
      selectedSession,
      yawDeg,
      pitchDeg,
      distance,
      lensMm,
      sensorWidth,
      targetSamples,
      resPreset,
      keyEnergy,
      worldStrength,
      denoise,
      wsStatus,
      demoMode,
      pushLog,
      triggerLoopbackRender,
    ],
  );

  const handleInjectStaleFrame = () => {
    if (!demoMode) return;
    const cur = monotonicRef.current;
    const staleRev = cur.rev > 1n ? cur.rev - 1n : 0n;
    const staleEpoch = cur.rev > 0n ? cur.epoch : Math.max(0, cur.epoch - 1);
    const [w, h] = resPreset.split('x').map(Number);
    const staleBuf = synthesizeDemoRFVFFrame({
      epoch: staleEpoch,
      rev: staleRev,
      samplesDone: 4,
      samplesTarget: targetSamples,
      width: w,
      height: h,
      yawDeg: yawDeg + 90,
      pitchDeg,
      lensMm,
      worldStrength,
      keyEnergy,
      denoise: false,
      elapsedMs: 999,
    });
    handleIncomingBinaryFrame(staleBuf);
  };

  const handleBurstTest = () => {
    for (let i = 1; i <= 10; i++) {
      const nextYaw = (yawDeg + i * 9) % 360;
      if (i === 10) setYawDeg(nextYaw);
      window.setTimeout(() => {
        sendCurrentDiff({ yaw: nextYaw });
      }, i * 25);
    }
  };

  const handleProvisionSession = async (e: React.FormEvent) => {
    e.preventDefault();
    setActionError(null);
    const res = await api.createSession({
      name: newSessName.trim() || 'Live_Session',
      manifest_hash: manifestHash,
      blender_version: '5.3.1',
      engine: newSessEngine,
      preferred_worker: newSessWorker || undefined,
      resolution_x: 960,
      resolution_y: 540,
    });
    await onRefresh();
    setSelectedSessionId(res.data.session_id);
    setCreatingSession(false);
  };

  const samplePct =
    hud.samplesTarget > 0 ? Math.min(100, (hud.samplesDone / hud.samplesTarget) * 100) : 0;

  return (
    <>
      {actionError && <div role="alert" className="api-error">{actionError}</div>}
      <div className="toolbar">
        <div className="toolbar-group">
          <select
            className="select mono"
            style={{ minWidth: 280 }}
            value={selectedSessionId}
            onChange={(e) => setSelectedSessionId(e.target.value)}
            aria-label="Select warm live session"
          >
            {sessions.length === 0 && <option value="">No Warm Sessions</option>}
            {sessions.map((s) => (
              <option key={s.session_id} value={s.session_id}>
                {s.name} ({s.assigned_worker_id} · {s.state})
              </option>
            ))}
          </select>

          <span
            className={`badge ${
              wsStatus === 'connected'
                ? 'badge-green'
                : wsStatus === 'loopback'
                  ? 'badge-cyan'
                  : 'badge-slate'
            }`}
          >
            <span className="badge-dot" />
            {wsStatus === 'connected'
              ? 'WS RFVF LIVE'
              : wsStatus === 'loopback'
                ? 'RFVF LOOPBACK (DEMO)'
                : wsStatus.toUpperCase()}
          </span>

          {selectedSession && (
            <span className="badge badge-slate mono">
              {selectedSession.engine} · Blender {selectedSession.blender_version}
            </span>
          )}
        </div>

        <div className="toolbar-group">
          <button
            type="button"
            className={`btn btn-sm${alphaChecker ? ' btn-cyan' : ''}`}
            onClick={() => setAlphaChecker((v) => !v)}
          >
            Alpha Grid
          </button>
          <button
            type="button"
            className="btn btn-sm mono"
            onClick={() => setFitMode((m) => (m === 'fit' ? '1:1' : 'fit'))}
          >
            Zoom: {fitMode}
          </button>
          <button
            type="button"
            className="btn btn-sm"
            onClick={() => setCreatingSession((v) => !v)}
          >
            <PlusIcon size={12} />
            New Session
          </button>
          {selectedSession && selectedSession.state !== 'CLOSED' && (
            <button
              type="button"
              className="btn btn-danger btn-sm"
              onClick={async () => {
                setActionError(null);
                try {
                  await api.closeSession(selectedSession.session_id);
                  await onRefresh();
                } catch (err) {
                  setActionError(errorMessage(err));
                }
              }}
            >
              Close Session
            </button>
          )}
        </div>
      </div>

      {creatingSession && (
        <form className="panel" onSubmit={(e) => void handleProvisionSession(e).catch((err) => setActionError(errorMessage(err)))}>
          <div className="panel-body toolbar">
            <div className="toolbar-group" style={{ flex: 1 }}>
              <input
                type="text"
                className="input"
                value={newSessName}
                onChange={(e) => setNewSessName(e.target.value)}
                placeholder="Session Name"
                style={{ minWidth: 200 }}
              />
              <input
                className="input mono"
                aria-label="Manifest SHA-256"
                placeholder="Manifest SHA-256"
                required
                pattern="[a-f0-9]{64}"
                value={manifestHash}
                onChange={(e) => setManifestHash(e.target.value)}
              />
              <select
                className="select mono"
                value={newSessEngine}
                onChange={(e) => setNewSessEngine(e.target.value as RenderEngine)}
              >
                <option value="CYCLES">CYCLES</option>
                <option value="BLENDER_EEVEE">BLENDER_EEVEE</option>
              </select>
              <select
                className="select mono"
                value={newSessWorker}
                onChange={(e) => setNewSessWorker(e.target.value)}
              >
                <option value="">Auto-select Ready Worker</option>
                {workers.map((w) => (
                  <option key={w.worker_id} value={w.worker_id}>
                    {w.hostname} ({w.status})
                  </option>
                ))}
              </select>
            </div>
            <div className="toolbar-group">
              <button type="button" className="btn btn-sm" onClick={() => setCreatingSession(false)}>
                Cancel
              </button>
              <button type="submit" className="btn btn-primary btn-sm">
                Provision Warm Daemon
              </button>
            </div>
          </div>
        </form>
      )}

      <div className="live-layout">
        {/* Left: HTML5 Canvas Viewport with RFVF HUD Overlay */}
        <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
          <div className={`viewport-stage${alphaChecker || hud.hasAlpha ? ' alpha-checker' : ''}`}>
            <canvas
              ref={canvasRef}
              className="viewport-canvas"
              style={
                fitMode === '1:1'
                  ? { width: hud.width || undefined, height: hud.height || undefined, maxWidth: 'none', maxHeight: 'none' }
                  : { width: '100%', height: '100%', objectFit: 'contain' }
              }
            />

            {/* Top-Left HUD: Epoch, Rev, Samples, Flags */}
            <div className="viewport-hud-top-left">
              <span className="hud-pill">
                <span className="hud-pill-label">Epoch</span>
                {hud.epoch}
              </span>
              <span className="hud-pill">
                <span className="hud-pill-label">Rev</span>
                {hud.rev.toString()}
              </span>
              <span className="hud-pill">
                <span className="hud-pill-label">Samples</span>
                {hud.samplesDone}/{hud.samplesTarget}
              </span>
              {hud.isFinal && <span className="hud-pill hud-pill-green">FINAL</span>}
              {hud.isDenoised && <span className="hud-pill hud-pill-green">DENOISED</span>}
              {hud.hasAlpha && <span className="hud-pill">ALPHA</span>}
              {hud.isDisplayReferred && <span className="hud-pill">DISPLAY-REF</span>}
            </div>

            {/* Top-Right HUD: Latency, Resolution, Codec, Stale Drops */}
            <div className="viewport-hud-top-right">
              <span className="hud-pill">
                <span className="hud-pill-label">Latency</span>
                {hud.elapsedMs} ms
              </span>
              <span className="hud-pill">
                {hud.width}×{hud.height}
              </span>
              <span className="hud-pill">{hud.codecName}</span>
              <span className={`hud-pill${hud.staleDropped > 0 ? ' hud-pill-warn' : ''}`}>
                <span className="hud-pill-label">Stale Drops</span>
                {hud.staleDropped}
              </span>
            </div>

            {/* Bottom HUD: Convergence Progress Bar & Parse Status */}
            <div className="viewport-hud-bottom">
              <div className="hud-pill" style={{ minWidth: 220, flexDirection: 'column', alignItems: 'stretch', gap: 4 }}>
                <div style={{ display: 'flex', justifyContent: 'space-between', fontSize: 10.5 }}>
                  <span>RFVF Stream · {hud.framesAccepted} frames</span>
                  <span>{samplePct.toFixed(0)}%</span>
                </div>
                <div className="vram-bar-track" style={{ height: 4 }}>
                  <div
                    className="vram-bar-fill"
                    style={{
                      width: `${samplePct.toFixed(1)}%`,
                      background: hud.isFinal ? 'var(--status-green)' : 'var(--accent-cyan)',
                    }}
                  />
                </div>
              </div>
              {hud.lastError && <span className="hud-pill hud-pill-warn">{hud.lastError}</span>}
            </div>
          </div>

          {/* Monotonic Revision Guard Diagnostics Bar */}
          <div className="panel">
            <div className="panel-body toolbar">
              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                <strong>Monotonic RFVF Drop Guard</strong> · Enforces{' '}
                <span className="mono">36B Big-Endian RFVF</span> +{' '}
                <span className="mono">(epoch, uint64 rev)</span> ordering. Zero stale frame overwrite.
              </div>
              <div className="toolbar-group">
                {demoMode && <button type="button" className="btn btn-sm" onClick={handleInjectStaleFrame}>
                  Inject Stale Rev (Test Drop)
                </button>}
                <button type="button" className="btn btn-cyan btn-sm" onClick={handleBurstTest}>
                  Burst 10× Orbit Diffs
                </button>
              </div>
            </div>
          </div>
        </div>

        {/* Right: Declarative Camera / Samples Quick Diff Tester */}
        <div className="panel">
          <div className="panel-header">
            <h3 className="panel-title">Camera &amp; Samples Diff Tester</h3>
            <span className="badge badge-amber mono">HOT RPC</span>
          </div>
          <div className="panel-body" style={{ display: 'flex', flexDirection: 'column', gap: 11 }}>
            <label className="field-label">
              <span className="range-row">
                <span>Camera Orbit Yaw</span>
                <span className="mono">{yawDeg}°</span>
              </span>
              <input
                type="range"
                min={0}
                max={360}
                value={yawDeg}
                onChange={(e) => {
                  const v = Number(e.target.value);
                  setYawDeg(v);
                  sendCurrentDiff({ yaw: v });
                }}
              />
            </label>

            <label className="field-label">
              <span className="range-row">
                <span>Camera Pitch</span>
                <span className="mono">{pitchDeg}°</span>
              </span>
              <input
                type="range"
                min={-45}
                max={75}
                value={pitchDeg}
                onChange={(e) => {
                  const v = Number(e.target.value);
                  setPitchDeg(v);
                  sendCurrentDiff({ pitch: v });
                }}
              />
            </label>

            <label className="field-label">
              <span className="range-row">
                <span>Orbit Distance</span>
                <span className="mono">{distance.toFixed(1)} m</span>
              </span>
              <input
                type="range"
                min={1.5}
                max={12}
                step={0.1}
                value={distance}
                onChange={(e) => {
                  const v = Number(e.target.value);
                  setDistance(v);
                  sendCurrentDiff({ dist: v });
                }}
              />
            </label>

            <div className="form-grid-2">
              <label className="field-label">
                Focal Length (mm)
                <input
                  type="number"
                  className="input mono"
                  min={14}
                  max={250}
                  value={lensMm}
                  onChange={(e) => setLensMm(Number(e.target.value))}
                />
              </label>
              <label className="field-label">
                Sensor Projection
                <select
                  className="select mono"
                  value={sensorWidth}
                  onChange={(e) => setSensorWidth(Number(e.target.value) as 36 | 72)}
                >
                  <option value={72}>72mm (View3D 1:1)</option>
                  <option value={36}>36mm (Camera)</option>
                </select>
              </label>
            </div>

            <div className="form-grid-2">
              <label className="field-label">
                Target Samples
                <input
                  type="number"
                  className="input mono"
                  min={4}
                  max={512}
                  step={4}
                  value={targetSamples}
                  onChange={(e) => setTargetSamples(Number(e.target.value))}
                />
              </label>
              <label className="field-label">
                Resolution
                <select
                  className="select mono"
                  value={resPreset}
                  onChange={(e) =>
                    setResPreset(e.target.value as '640x360' | '960x540' | '1280x720')
                  }
                >
                  <option value="640x360">640×360</option>
                  <option value="960x540">960×540</option>
                  <option value="1280x720">1280×720</option>
                </select>
              </label>
            </div>

            <div className="form-grid-2">
              <label className="field-label">
                Key Light ({keyEnergy}W)
                <input
                  type="range"
                  min={20}
                  max={300}
                  value={keyEnergy}
                  onChange={(e) => setKeyEnergy(Number(e.target.value))}
                />
              </label>
              <label className="field-label">
                World ({worldStrength.toFixed(2)})
                <input
                  type="range"
                  min={0.2}
                  max={2.0}
                  step={0.05}
                  value={worldStrength}
                  onChange={(e) => setWorldStrength(Number(e.target.value))}
                />
              </label>
            </div>

            <label style={{ display: 'inline-flex', alignItems: 'center', gap: 7, fontSize: 12 }}>
              <input
                type="checkbox"
                checked={denoise}
                onChange={(e) => setDenoise(e.target.checked)}
              />
              Enable Viewport OIDN Denoise
            </label>

            <button
              type="button"
              className="btn btn-primary"
              disabled={!selectedSession}
              onClick={() => sendCurrentDiff()}
            >
              <PlayIcon size={12} />
              Send Declarative SessionDiff
            </button>

            {/* Diff & Revision Log */}
            <div style={{ borderTop: '1px solid var(--border-subtle)', paddingTop: 10 }}>
              <div style={{ fontSize: 11, fontWeight: 600, color: 'var(--text-muted)', marginBottom: 6 }}>
                REVISION &amp; DIFF STREAM LOG
              </div>
              <div
                className="mono"
                style={{
                  maxHeight: 170,
                  overflowY: 'auto',
                  display: 'flex',
                  flexDirection: 'column',
                  gap: 4,
                  fontSize: 10.5,
                }}
              >
                {diffLog.map((item) => (
                  <div
                    key={item.id}
                    style={{
                      display: 'flex',
                      gap: 6,
                      padding: '3px 6px',
                      borderRadius: 4,
                      background:
                        item.direction === 'DROP'
                          ? 'rgba(245, 158, 11, 0.12)'
                          : 'var(--bg-inset)',
                      color:
                        item.direction === 'DROP'
                          ? '#fde68a'
                          : item.direction === 'TX'
                            ? '#7dd3fc'
                            : 'var(--text-secondary)',
                    }}
                  >
                    <span style={{ color: 'var(--text-muted)' }}>{item.time}</span>
                    <strong>{item.direction}</strong>
                    <span style={{ overflow: 'hidden', textOverflow: 'ellipsis' }}>{item.summary}</span>
                  </div>
                ))}
                {diffLog.length === 0 && (
                  <div style={{ color: 'var(--text-muted)' }}>Waiting for diffs or RFVF frames…</div>
                )}
              </div>
            </div>
          </div>
        </div>
      </div>
    </>
  );
};
