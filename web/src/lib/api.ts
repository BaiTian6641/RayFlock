// SPDX-License-Identifier: Apache-2.0
import {
  DEMO_ARTIFACTS_BY_JOB,
  DEMO_AUDIT_EVENTS,
  DEMO_HEALTH,
  DEMO_JOBS,
  DEMO_SESSIONS,
  DEMO_TASKS_BY_JOB,
  DEMO_TOKENS,
  DEMO_WORKERS,
} from './demoData';
import type {
  APIError,
  Artifact,
  AuditEvent,
  AuthTokenRecord,
  CreateJobRequest,
  CreateRenderSetRequest,
  CreateSessionRequest,
  CreateTokenRequest,
  CreateTokenResponse,
  HealthResponse,
  Job,
  JobDetailResponse,
  SessionDiff,
  SessionEvent,
  StopMode,
  Task,
  WarmSession,
  WorkerPolicy,
  WorkerRecord,
} from './types';

const TOKEN_STORAGE_KEY = 'rayflock.auth.token';
const BASE_URL_STORAGE_KEY = 'rayflock.api.baseUrl';

export class RayFlockAPIError extends Error {
  readonly status: number;
  readonly apiError?: APIError;

  constructor(status: number, message: string, apiError?: APIError) {
    super(message);
    this.name = 'RayFlockAPIError';
    this.status = status;
    this.apiError = apiError;
  }
}

export function getStoredToken(): string {
  try {
    return window.localStorage.getItem(TOKEN_STORAGE_KEY) ?? '';
  } catch {
    return '';
  }
}

export function setStoredToken(token: string): void {
  try {
    const trimmed = token.trim();
    if (trimmed) {
      window.localStorage.setItem(TOKEN_STORAGE_KEY, trimmed);
    } else {
      window.localStorage.removeItem(TOKEN_STORAGE_KEY);
    }
  } catch {
    // ignore storage errors in restricted contexts
  }
}

export function getStoredBaseUrl(): string {
  try {
    return (window.localStorage.getItem(BASE_URL_STORAGE_KEY) ?? '').replace(/\/+$/, '');
  } catch {
    return '';
  }
}

export function setStoredBaseUrl(url: string): void {
  try {
    const cleaned = url.trim().replace(/\/+$/, '');
    if (cleaned) {
      window.localStorage.setItem(BASE_URL_STORAGE_KEY, cleaned);
    } else {
      window.localStorage.removeItem(BASE_URL_STORAGE_KEY);
    }
  } catch {
    // ignore
  }
}

export function buildApiUrl(path: string): string {
  const base = getStoredBaseUrl();
  if (!base) {
    return path;
  }
  return `${base}${path.startsWith('/') ? path : `/${path}`}`;
}

export function buildWsUrl(path: string): string {
  const base = getStoredBaseUrl();
  let wsOrigin: string;
  if (base) {
    wsOrigin = base.replace(/^http:\/\//i, 'ws://').replace(/^https:\/\//i, 'wss://');
  } else {
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    wsOrigin = `${proto}//${window.location.host}`;
  }
  const normalizedPath = path.startsWith('/') ? path : `/${path}`;
  const token = getStoredToken();
  const sep = normalizedPath.includes('?') ? '&' : '?';
  return token
    ? `${wsOrigin}${normalizedPath}${sep}token=${encodeURIComponent(token)}`
    : `${wsOrigin}${normalizedPath}`;
}

async function requestJSON<T>(
  path: string,
  init: RequestInit = {},
  timeoutMs = 6000,
): Promise<T> {
  const controller = new AbortController();
  const timer = window.setTimeout(() => controller.abort(), timeoutMs);
  const headers = new Headers(init.headers);
  if (!headers.has('Accept')) {
    headers.set('Accept', 'application/json');
  }
  if (init.body && typeof init.body === 'string' && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json');
  }
  const token = getStoredToken();
  if (token && !headers.has('Authorization')) {
    headers.set('Authorization', `Bearer ${token}`);
  }

  try {
    const resp = await fetch(buildApiUrl(path), {
      ...init,
      headers,
      signal: controller.signal,
    });
    if (!resp.ok) {
      let parsed: APIError | undefined;
      try {
        parsed = (await resp.json()) as APIError;
      } catch {
        // non-JSON error body
      }
      throw new RayFlockAPIError(
        resp.status,
        parsed?.message || `HTTP ${resp.status} ${resp.statusText}`,
        parsed,
      );
    }
    if (resp.status === 204) {
      return undefined as T;
    }
    const text = await resp.text();
    if (!text) {
      return undefined as T;
    }
    return JSON.parse(text) as T;
  } finally {
    window.clearTimeout(timer);
  }
}

function unwrapArray<T>(data: unknown, keys: string[]): T[] {
  if (Array.isArray(data)) {
    return data as T[];
  }
  if (data && typeof data === 'object') {
    const rec = data as Record<string, unknown>;
    for (const k of keys) {
      if (Array.isArray(rec[k])) {
        return rec[k] as T[];
      }
    }
  }
  return [];
}

let backendUnreachable = false;

function isNetworkOrUnavailableError(err: unknown, allowNotFoundFallback = false): boolean {
  if (err instanceof RayFlockAPIError) {
    if (err.status === 502 || err.status === 503 || err.status === 504) {
      return true;
    }
    if ((allowNotFoundFallback || backendUnreachable) && err.status === 404) {
      return true;
    }
    return false;
  }
  return true;
}

export interface ApiResult<T> {
  data: T;
  demoMode: boolean;
}

// Mutable local demo store so actions work smoothly when backend is offline.
let demoWorkersState: WorkerRecord[] = structuredClone(DEMO_WORKERS);
let demoJobsState: Job[] = structuredClone(DEMO_JOBS);
const demoTasksState: Record<string, Task[]> = structuredClone(DEMO_TASKS_BY_JOB);
const demoArtifactsState: Record<string, Artifact[]> = structuredClone(DEMO_ARTIFACTS_BY_JOB);
let demoSessionsState: WarmSession[] = structuredClone(DEMO_SESSIONS);
let demoTokensState: AuthTokenRecord[] = structuredClone(DEMO_TOKENS);
let demoAuditState: AuditEvent[] = structuredClone(DEMO_AUDIT_EVENTS);

function appendDemoAudit(
  entity_type: string,
  entity_id: string,
  event_type: string,
  payload: Record<string, unknown>,
): void {
  const nextSeq = (demoAuditState[0]?.seq ?? 1000) + 1;
  demoAuditState = [
    {
      seq: nextSeq,
      entity_type,
      entity_id,
      event_type,
      payload,
      created_at: new Date().toISOString(),
    },
    ...demoAuditState,
  ].slice(0, 200);
}

export const api = {
  async getHealth(): Promise<ApiResult<HealthResponse>> {
    try {
      const data = await requestJSON<HealthResponse>('/api/v1/health', { method: 'GET' }, 3500);
      backendUnreachable = false;
      return { data, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err, true)) {
        backendUnreachable = true;
        return {
          data: {
            ...DEMO_HEALTH,
            workers_ready: demoWorkersState.filter((w) => w.status === 'ready').length,
            workers_total: demoWorkersState.length,
            jobs_running: demoJobsState.filter((j) => j.state === 'RUNNING').length,
            jobs_queued: demoJobsState.filter((j) => j.state === 'QUEUED').length,
            sessions_active: demoSessionsState.filter((s) => s.state !== 'CLOSED' && s.state !== 'EXPIRED').length,
            timestamp: new Date().toISOString(),
          },
          demoMode: true,
        };
      }
      throw err;
    }
  },

  async listNodes(): Promise<ApiResult<WorkerRecord[]>> {
    try {
      const raw = await requestJSON<unknown>('/api/v1/nodes');
      return { data: unwrapArray<WorkerRecord>(raw, ['nodes', 'workers', 'items']), demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        return { data: structuredClone(demoWorkersState), demoMode: true };
      }
      throw err;
    }
  },

  async updateNodePolicy(workerId: string, policy: WorkerPolicy): Promise<ApiResult<WorkerRecord>> {
    try {
      const data = await requestJSON<WorkerRecord>(`/api/v1/nodes/${encodeURIComponent(workerId)}/policy`, {
        method: 'PUT',
        body: JSON.stringify(policy),
      });
      return { data, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        const idx = demoWorkersState.findIndex((w) => w.worker_id === workerId);
        if (idx < 0) {
          throw new RayFlockAPIError(404, `Worker ${workerId} not found`);
        }
        const prev = demoWorkersState[idx];
        const updated: WorkerRecord = {
          ...prev,
          status: policy.status ?? prev.status,
          local_override_mode: policy.local_override_mode ?? prev.local_override_mode,
          schedule_grid: policy.schedule_grid ?? prev.schedule_grid,
          vram_reserved_user_mb: policy.vram_reserved_user_mb ?? prev.vram_reserved_user_mb,
          cpu_thread_limit: policy.cpu_thread_limit ?? prev.cpu_thread_limit,
          allow_autoexec: policy.allow_autoexec ?? prev.allow_autoexec,
          updated_at: new Date().toISOString(),
        };
        demoWorkersState = demoWorkersState.map((w, i) => (i === idx ? updated : w));
        appendDemoAudit('worker', workerId, 'policy_updated', {
          status: updated.status,
          local_override_mode: updated.local_override_mode,
          vram_reserved_user_mb: updated.vram_reserved_user_mb,
        });
        return { data: structuredClone(updated), demoMode: true };
      }
      throw err;
    }
  },

  async listJobs(): Promise<ApiResult<Job[]>> {
    try {
      const raw = await requestJSON<unknown>('/api/v1/jobs');
      return { data: unwrapArray<Job>(raw, ['jobs', 'items']), demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        return { data: structuredClone(demoJobsState), demoMode: true };
      }
      throw err;
    }
  },

  async getJob(jobId: string): Promise<ApiResult<JobDetailResponse>> {
    try {
      const raw = await requestJSON<JobDetailResponse | (Job & { tasks?: Task[]; artifacts?: Artifact[] })>(
        `/api/v1/jobs/${encodeURIComponent(jobId)}`,
      );
      if ('job' in raw && raw.job) {
        return {
          data: {
            job: raw.job,
            tasks: raw.tasks ?? [],
            artifacts: raw.artifacts ?? [],
          },
          demoMode: false,
        };
      }
      const flat = raw as Job & { tasks?: Task[]; artifacts?: Artifact[] };
      return {
        data: {
          job: flat,
          tasks: flat.tasks ?? [],
          artifacts: flat.artifacts ?? [],
        },
        demoMode: false,
      };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        const job = demoJobsState.find((j) => j.job_id === jobId);
        if (!job) {
          throw new RayFlockAPIError(404, `Job ${jobId} not found`);
        }
        return {
          data: {
            job: structuredClone(job),
            tasks: structuredClone(demoTasksState[jobId] ?? []),
            artifacts: structuredClone(demoArtifactsState[jobId] ?? []),
          },
          demoMode: true,
        };
      }
      throw err;
    }
  },

  async createJob(req: CreateJobRequest): Promise<ApiResult<Job>> {
    try {
      const data = await requestJSON<Job>('/api/v1/jobs', {
        method: 'POST',
        body: JSON.stringify(req),
      });
      return { data, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        const totalFrames = Math.max(
          1,
          Math.floor((req.spec.frame_end - req.spec.frame_start) / Math.max(1, req.spec.frame_step)) + 1,
        );
        const degradeNotes: string[] = [];
        let mode = req.mode;
        if (req.spec.has_cryptomatte && mode === 'STILL_CLUSTER_CYCLES') {
          mode = 'STILL_SINGLE';
          degradeNotes.push('Pre-Flight Gate: Strict Cryptomatte detected — auto-degraded to single-node STILL_SINGLE.');
        }
        if (req.requires_osl) {
          degradeNotes.push('Pre-Flight Gate: OSL enabled — Apple Silicon Metal nodes excluded.');
        }
        const job: Job = {
          job_id: `job-${Math.random().toString(16).slice(2, 10)}`,
          render_set_id: req.render_set_id,
          name: req.name,
          mode,
          engine: req.engine,
          fidelity_tier: req.fidelity_tier,
          finalizer_profile: req.finalizer_profile,
          state: 'QUEUED',
          priority: req.priority,
          blender_version: req.blender_version,
          manifest_hash: req.manifest_hash,
          spec: req.spec,
          scout_peak_vram_mb: 0,
          min_vram_mb: req.min_vram_mb ?? 4096,
          requires_osl: Boolean(req.requires_osl),
          affinity_fingerprint: req.affinity_fingerprint ?? '',
          allow_autoexec: Boolean(req.allow_autoexec),
          total_samples: req.spec.samples * totalFrames,
          completed_samples: 0,
          total_frames: totalFrames,
          completed_frames: 0,
          progress_pct: 0,
          degrade_notes: degradeNotes,
          created_by: 'monitor-ui',
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString(),
        };
        demoJobsState = [job, ...demoJobsState];
        appendDemoAudit('job', job.job_id, 'job_submitted', { name: job.name, mode: job.mode, priority: job.priority });
        return { data: structuredClone(job), demoMode: true };
      }
      throw err;
    }
  },

  async createRenderSet(req: CreateRenderSetRequest): Promise<ApiResult<Job[]>> {
    try {
      const raw = await requestJSON<unknown>('/api/v1/render-sets', {
        method: 'POST',
        body: JSON.stringify(req),
      });
      return { data: unwrapArray<Job>(raw, ['jobs', 'items']), demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        const setId = `rset-${Math.random().toString(16).slice(2, 8)}`;
        const created: Job[] = [];
        for (const variant of req.variants) {
          const res = await api.createJob({
            ...req.base_job,
            render_set_id: setId,
            name: `${req.name} · ${variant.name}`,
            spec: {
              ...req.base_job.spec,
              scene_name: variant.scene_name,
              camera_name: variant.camera_name,
              view_layer: variant.view_layer,
              frame_start: variant.frame_start,
              frame_end: variant.frame_end,
              frame_step: variant.frame_step,
              samples: variant.samples ?? req.base_job.spec.samples,
              resolution_x: variant.resolution_x ?? req.base_job.spec.resolution_x,
              resolution_y: variant.resolution_y ?? req.base_job.spec.resolution_y,
            },
          });
          created.push(res.data);
        }
        return { data: created, demoMode: true };
      }
      throw err;
    }
  },

  async pauseJob(jobId: string, mode: StopMode = 'GRACEFUL'): Promise<ApiResult<Job>> {
    try {
      const data = await requestJSON<Job>(`/api/v1/jobs/${encodeURIComponent(jobId)}/pause`, {
        method: 'POST',
        body: JSON.stringify({ mode }),
      });
      return { data, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        demoJobsState = demoJobsState.map((j) =>
          j.job_id === jobId ? { ...j, state: 'PAUSED', updated_at: new Date().toISOString() } : j,
        );
        const found = demoJobsState.find((j) => j.job_id === jobId);
        if (!found) {
          throw new RayFlockAPIError(404, `Job ${jobId} not found`);
        }
        appendDemoAudit('job', jobId, 'job_paused', { mode });
        return { data: structuredClone(found), demoMode: true };
      }
      throw err;
    }
  },

  async resumeJob(jobId: string): Promise<ApiResult<Job>> {
    try {
      const data = await requestJSON<Job>(`/api/v1/jobs/${encodeURIComponent(jobId)}/resume`, {
        method: 'POST',
      });
      return { data, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        demoJobsState = demoJobsState.map((j) =>
          j.job_id === jobId ? { ...j, state: 'RUNNING', updated_at: new Date().toISOString() } : j,
        );
        const found = demoJobsState.find((j) => j.job_id === jobId);
        if (!found) {
          throw new RayFlockAPIError(404, `Job ${jobId} not found`);
        }
        appendDemoAudit('job', jobId, 'job_resumed', {});
        return { data: structuredClone(found), demoMode: true };
      }
      throw err;
    }
  },

  async cancelJob(jobId: string): Promise<ApiResult<Job>> {
    try {
      const data = await requestJSON<Job>(`/api/v1/jobs/${encodeURIComponent(jobId)}`, {
        method: 'DELETE',
      });
      return { data, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        demoJobsState = demoJobsState.map((j) =>
          j.job_id === jobId ? { ...j, state: 'CANCELED', updated_at: new Date().toISOString() } : j,
        );
        const found = demoJobsState.find((j) => j.job_id === jobId);
        if (!found) {
          throw new RayFlockAPIError(404, `Job ${jobId} not found`);
        }
        appendDemoAudit('job', jobId, 'job_canceled', {});
        return { data: structuredClone(found), demoMode: true };
      }
      throw err;
    }
  },

  getArtifactUrl(jobId: string, artifactName: string): string {
    return buildApiUrl(
      `/api/v1/jobs/${encodeURIComponent(jobId)}/artifacts/${encodeURIComponent(artifactName)}`,
    );
  },

  async downloadArtifact(jobId: string, artifactName: string): Promise<{ demoMode: boolean }> {
    const token = getStoredToken();
    const headers: Record<string, string> = {};
    if (token) {
      headers.Authorization = `Bearer ${token}`;
    }
    try {
      const resp = await fetch(api.getArtifactUrl(jobId, artifactName), { headers });
      if (!resp.ok) {
        throw new RayFlockAPIError(resp.status, `Download failed: HTTP ${resp.status}`);
      }
      const blob = await resp.blob();
      triggerBrowserDownload(blob, artifactName);
      return { demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        const stub = new Blob(
          [
            `RayFlock Offline Demo Artifact Placeholder\nJob: ${jobId}\nArtifact: ${artifactName}\nGenerated: ${new Date().toISOString()}\n`,
          ],
          { type: 'text/plain;charset=utf-8' },
        );
        triggerBrowserDownload(stub, `${artifactName}.demo.txt`);
        return { demoMode: true };
      }
      throw err;
    }
  },

  async listSessions(): Promise<ApiResult<WarmSession[]>> {
    try {
      const raw = await requestJSON<unknown>('/api/v1/sessions');
      return { data: unwrapArray<WarmSession>(raw, ['sessions', 'items']), demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        return { data: structuredClone(demoSessionsState), demoMode: true };
      }
      throw err;
    }
  },

  async getSession(sessionId: string): Promise<ApiResult<WarmSession>> {
    try {
      const data = await requestJSON<WarmSession>(`/api/v1/sessions/${encodeURIComponent(sessionId)}`);
      return { data, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        const found = demoSessionsState.find((s) => s.session_id === sessionId);
        if (!found) {
          throw new RayFlockAPIError(404, `Session ${sessionId} not found`);
        }
        return { data: structuredClone(found), demoMode: true };
      }
      throw err;
    }
  },

  async createSession(req: CreateSessionRequest): Promise<ApiResult<WarmSession>> {
    try {
      const data = await requestJSON<WarmSession>('/api/v1/sessions', {
        method: 'POST',
        body: JSON.stringify(req),
      });
      return { data, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        const readyWorker =
          demoWorkersState.find((w) => w.worker_id === req.preferred_worker) ??
          demoWorkersState.find((w) => w.status === 'ready') ??
          demoWorkersState[0];
        const sess: WarmSession = {
          session_id: `sess-${Math.random().toString(16).slice(2, 10)}`,
          name: req.name,
          manifest_hash: req.manifest_hash,
          assigned_worker_id: readyWorker?.worker_id ?? 'wrk-blackwell-01',
          state: 'WARM',
          blender_version: req.blender_version,
          engine: req.engine,
          epoch: 1,
          latest_rev: 0,
          applied_rev: 0,
          completed_rev: 0,
          lease_expires_at: new Date(Date.now() + 1800 * 1000).toISOString(),
          created_by: 'monitor-ui',
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString(),
        };
        demoSessionsState = [sess, ...demoSessionsState];
        appendDemoAudit('session', sess.session_id, 'warm_session_created', {
          name: sess.name,
          worker: sess.assigned_worker_id,
        });
        return { data: structuredClone(sess), demoMode: true };
      }
      throw err;
    }
  },

  async closeSession(sessionId: string): Promise<ApiResult<void>> {
    try {
      await requestJSON<void>(`/api/v1/sessions/${encodeURIComponent(sessionId)}`, {
        method: 'DELETE',
      });
      return { data: undefined, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        demoSessionsState = demoSessionsState.map((s) =>
          s.session_id === sessionId ? { ...s, state: 'CLOSED', updated_at: new Date().toISOString() } : s,
        );
        appendDemoAudit('session', sessionId, 'warm_session_closed', {});
        return { data: undefined, demoMode: true };
      }
      throw err;
    }
  },

  async listTokens(): Promise<ApiResult<AuthTokenRecord[]>> {
    try {
      const raw = await requestJSON<unknown>('/api/v1/tokens');
      return { data: unwrapArray<AuthTokenRecord>(raw, ['tokens', 'items']), demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        return { data: structuredClone(demoTokensState), demoMode: true };
      }
      throw err;
    }
  },

  async createToken(req: CreateTokenRequest): Promise<ApiResult<CreateTokenResponse>> {
    try {
      const data = await requestJSON<CreateTokenResponse>('/api/v1/tokens', {
        method: 'POST',
        body: JSON.stringify(req),
      });
      return { data, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        const prefixMap = {
          admin: 'rf_adm_',
          client: 'rf_cli_',
          join: 'rf_join_',
        } as const;
        const randHex = Array.from({ length: 24 }, () =>
          Math.floor(Math.random() * 16).toString(16),
        ).join('');
        const fullToken = `${prefixMap[req.role]}${randHex}`;
        const pin = String(Math.floor(100000 + Math.random() * 900000));
        const record: AuthTokenRecord = {
          token_id: `tok-${randHex.slice(0, 8)}`,
          token_prefix: fullToken.slice(0, prefixMap[req.role].length + 4),
          role: req.role,
          subject_id: req.subject_id,
          scopes:
            req.scopes && req.scopes.length > 0
              ? req.scopes
              : req.role === 'admin'
                ? ['admin:*']
                : req.role === 'join'
                  ? ['node:join']
                  : ['jobs:*', 'sessions:*', 'cas:*'],
          single_use: req.role === 'join' ? true : Boolean(req.single_use),
          expires_at:
            req.ttl_seconds && req.ttl_seconds > 0
              ? new Date(Date.now() + req.ttl_seconds * 1000).toISOString()
              : undefined,
          created_at: new Date().toISOString(),
        };
        demoTokensState = [record, ...demoTokensState];
        appendDemoAudit('token', record.token_id, 'token_minted', {
          role: record.role,
          subject_id: record.subject_id,
        });
        return {
          data: {
            token: fullToken,
            pairing_code: req.role === 'join' ? `${pin.slice(0, 3)}-${pin.slice(3)}` : undefined,
            record: structuredClone(record),
          },
          demoMode: true,
        };
      }
      throw err;
    }
  },

  async revokeToken(tokenId: string): Promise<ApiResult<void>> {
    try {
      await requestJSON<void>(`/api/v1/tokens/${encodeURIComponent(tokenId)}`, {
        method: 'DELETE',
      });
      return { data: undefined, demoMode: false };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        demoTokensState = demoTokensState.map((t) =>
          t.token_id === tokenId ? { ...t, revoked_at: new Date().toISOString() } : t,
        );
        appendDemoAudit('token', tokenId, 'token_revoked', {});
        return { data: undefined, demoMode: true };
      }
      throw err;
    }
  },

  getDemoAuditEvents(): AuditEvent[] {
    return structuredClone(demoAuditState);
  },

  async downloadDiagnosticsBundle(): Promise<{ demoMode: boolean; filename: string }> {
    const token = getStoredToken();
    const headers: Record<string, string> = {};
    if (token) {
      headers.Authorization = `Bearer ${token}`;
    }
    const stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
    try {
      const resp = await fetch(buildApiUrl('/api/v1/diagnostics/bundle'), { headers });
      if (!resp.ok) {
        throw new RayFlockAPIError(resp.status, `Diagnostics export failed: HTTP ${resp.status}`);
      }
      const blob = await resp.blob();
      const filename = `rayflock-doctor-${stamp}.tar.gz`;
      triggerBrowserDownload(blob, filename);
      return { demoMode: false, filename };
    } catch (err) {
      if (isNetworkOrUnavailableError(err)) {
        const snapshot = {
          generated_at: new Date().toISOString(),
          redacted: true,
          note: 'Offline demo bundle (backend Manager unreachable); tokens and host secrets omitted.',
          health: DEMO_HEALTH,
          workers: demoWorkersState.map((w) => ({
            worker_id: w.worker_id,
            os: w.os,
            arch: w.arch,
            status: w.status,
            session_type: w.session_type,
            uma_pressure_level: w.uma_pressure_level,
            gpus: w.gpu_devices.map((g) => ({
              name: g.name,
              backend: g.backend,
              driver_version: g.driver_version,
              sw_power_cap_active: g.sw_power_cap_active,
              hw_thermal_slowdown: g.hw_thermal_slowdown,
              ecc_uncorrected_errors: g.ecc_uncorrected_errors,
            })),
          })),
          recent_audit_events: demoAuditState.slice(0, 20),
        };
        const filename = `rayflock-doctor-demo-${stamp}.json`;
        triggerBrowserDownload(
          new Blob([JSON.stringify(snapshot, null, 2)], { type: 'application/json' }),
          filename,
        );
        return { demoMode: true, filename };
      }
      throw err;
    }
  },
};

export interface EventsWSHandlers {
  onOpen?: () => void;
  onClose?: () => void;
  onError?: () => void;
  onEvent: (event: AuditEvent) => void;
}

export function connectEventsWS(handlers: EventsWSHandlers): () => void {
  let ws: WebSocket | null = null;
  let closed = false;
  let retryMs = 1500;
  let retryTimer: number | null = null;

  const connect = () => {
    if (closed) return;
    try {
      ws = new WebSocket(buildWsUrl('/api/v1/ws/events'));
      ws.onopen = () => {
        retryMs = 1500;
        handlers.onOpen?.();
      };
      ws.onmessage = (ev) => {
        if (typeof ev.data !== 'string') return;
        try {
          const parsed = JSON.parse(ev.data) as Partial<AuditEvent> & {
            type?: string;
            data?: Record<string, unknown>;
          };
          const normalized: AuditEvent = {
            seq: parsed.seq ?? Date.now(),
            entity_type: parsed.entity_type ?? 'cluster',
            entity_id: parsed.entity_id ?? '-',
            event_type: parsed.event_type ?? parsed.type ?? 'event',
            payload: parsed.payload ?? parsed.data ?? {},
            created_at: parsed.created_at ?? new Date().toISOString(),
          };
          handlers.onEvent(normalized);
        } catch {
          // ignore malformed non-JSON messages
        }
      };
      ws.onerror = () => {
        handlers.onError?.();
      };
      ws.onclose = () => {
        handlers.onClose?.();
        if (!closed) {
          retryTimer = window.setTimeout(connect, retryMs);
          retryMs = Math.min(15000, Math.round(retryMs * 1.6));
        }
      };
    } catch {
      handlers.onError?.();
    }
  };

  connect();

  return () => {
    closed = true;
    if (retryTimer !== null) {
      window.clearTimeout(retryTimer);
    }
    ws?.close();
  };
}

export interface SessionWSConnection {
  sendDiff: (diff: SessionDiff) => boolean;
  close: () => void;
}

export interface SessionWSHandlers {
  onOpen?: () => void;
  onClose?: () => void;
  onError?: () => void;
  onBinaryFrame: (buffer: ArrayBuffer) => void;
  onSessionEvent?: (event: SessionEvent) => void;
}

export function connectSessionWS(
  sessionId: string,
  handlers: SessionWSHandlers,
): SessionWSConnection {
  const ws = new WebSocket(buildWsUrl(`/api/v1/ws/sessions/${encodeURIComponent(sessionId)}`));
  ws.binaryType = 'arraybuffer';

  ws.onopen = () => handlers.onOpen?.();
  ws.onclose = () => handlers.onClose?.();
  ws.onerror = () => handlers.onError?.();
  ws.onmessage = (ev) => {
    if (ev.data instanceof ArrayBuffer) {
      handlers.onBinaryFrame(ev.data);
      return;
    }
    if (ev.data instanceof Blob) {
      void ev.data.arrayBuffer().then((buf) => handlers.onBinaryFrame(buf));
      return;
    }
    if (typeof ev.data === 'string') {
      try {
        const parsed = JSON.parse(ev.data) as SessionEvent;
        handlers.onSessionEvent?.(parsed);
      } catch {
        // ignore non-JSON control text
      }
    }
  };

  return {
    sendDiff(diff: SessionDiff): boolean {
      if (ws.readyState !== WebSocket.OPEN) {
        return false;
      }
      ws.send(JSON.stringify(diff));
      return true;
    },
    close(): void {
      ws.close();
    },
  };
}

function triggerBrowserDownload(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}
