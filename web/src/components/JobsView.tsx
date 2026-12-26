// SPDX-License-Identifier: Apache-2.0
import React, { useEffect, useMemo, useRef, useState } from 'react';
import { api, errorMessage } from '../lib/api';
import { synthesizeDemoRFVFFrame } from '../lib/demoData';
import { parseRFVFFrame } from '../lib/rfvf';
import type {
  Artifact,
  CreateJobRequest,
  CreateRenderSetRequest,
  FidelityTier,
  FinalizerProfile,
  Job,
  JobMode,
  JobState,
  RenderEngine,
  RenderSetVariant,
  Task,
} from '../lib/types';
import { AlertIcon, DownloadIcon, PauseIcon, PlayIcon, PlusIcon } from './Icons';

interface JobsViewProps {
  jobs: Job[];
  demoMode: boolean;
  onRefresh: () => Promise<void>;
}

function JobPreview({ jobId, name }: { jobId: string; name: string }) {
  const [url, setUrl] = useState<string>();
  const [error, setError] = useState<string>();

  useEffect(() => {
    const controller = new AbortController();
    let objectUrl: string | undefined;
    void api.fetchArtifact(jobId, name, controller.signal).then((blob) => {
      if (controller.signal.aborted) return;
      objectUrl = URL.createObjectURL(blob);
      setUrl(objectUrl);
    }).catch((err) => {
      if (!controller.signal.aborted) setError(errorMessage(err));
    });
    return () => {
      controller.abort();
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [jobId, name]);

  if (error) return <div className="api-error" role="alert">{error}</div>;
  if (!url) return <span>Loading preview…</span>;
  return <img src={url} alt="Progressive preview" onError={() => setError('Cannot decode preview image')} />;
}

function jobStateBadge(state: JobState): string {
  switch (state) {
    case 'RUNNING':
      return 'badge-cyan';
    case 'COMPLETED':
      return 'badge-green';
    case 'MERGING':
      return 'badge-purple';
    case 'PAUSED':
      return 'badge-yellow';
    case 'FAILED':
      return 'badge-red';
    case 'QUEUED':
      return 'badge-amber';
    case 'CANCELED':
    default:
      return 'badge-slate';
  }
}

function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

const DEFAULT_MANIFEST_HASH = '8d969eef6ecad3c29a3a629280e686cf0c3f5d5a86aff3ca12020c923adc6c92';

export const JobsView: React.FC<JobsViewProps> = ({ jobs, demoMode, onRefresh }) => {
  const [stateFilter, setStateFilter] = useState<'ALL' | JobState>('ALL');
  const [selectedJobId, setSelectedJobId] = useState<string | null>(() => jobs[0]?.job_id ?? null);
  const [tasks, setTasks] = useState<Task[]>([]);
  const [artifacts, setArtifacts] = useState<Artifact[]>([]);
  const [actionError, setActionError] = useState<string | null>(null);
  const [detailError, setDetailError] = useState<string | null>(null);
  const [actionBusy, setActionBusy] = useState(false);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [submitMode, setSubmitMode] = useState<'single' | 'renderset'>('single');
  const [notice, setNotice] = useState<string | null>(null);
  const previewCanvasRef = useRef<HTMLCanvasElement | null>(null);

  // Submission drawer form state
  const [formName, setFormName] = useState('Product_Hero_Cycles_4K');
  const [formJobMode, setFormJobMode] = useState<JobMode>('STILL_CLUSTER_CYCLES');
  const [formEngine, setFormEngine] = useState<RenderEngine>('CYCLES');
  const [formFidelity, setFormFidelity] = useState<FidelityTier>('VISUAL');
  const [formFinalizer, setFormFinalizer] = useState<FinalizerProfile>('REPLAY_VERIFIED');
  const [formPriority, setFormPriority] = useState(70);
  const [formBlenderVersion, setFormBlenderVersion] = useState('5.3.1');
  const [formManifestHash, setFormManifestHash] = useState(demoMode ? DEFAULT_MANIFEST_HASH : '');
  const [formScene, setFormScene] = useState('Studio_Main');
  const [formCamera, setFormCamera] = useState('Cam_Hero_85mm');
  const [formViewLayer, setFormViewLayer] = useState('Beauty');
  const [formFrameStart, setFormFrameStart] = useState(1);
  const [formFrameEnd, setFormFrameEnd] = useState(1);
  const [formResX, setFormResX] = useState(1920);
  const [formResY, setFormResY] = useState(1080);
  const [formSamples, setFormSamples] = useState(512);
  const [formSeed, setFormSeed] = useState(1337);
  const [formOutputFormat, setFormOutputFormat] = useState('OPEN_EXR_MULTILAYER');
  const [formDenoisePolicy, setFormDenoisePolicy] = useState('UNIFIED_OIDN');
  const [formMinVram, setFormMinVram] = useState(8192);
  const [formHasCrypto, setFormHasCrypto] = useState(false);
  const [formRequiresOsl, setFormRequiresOsl] = useState(false);
  const [variants, setVariants] = useState<RenderSetVariant[]>([
    {
      name: 'Hero_85mm',
      scene_name: 'Studio_Main',
      camera_name: 'Cam_Hero_85mm',
      view_layer: 'Beauty',
      frame_start: 1,
      frame_end: 1,
      frame_step: 1,
      samples: 512,
    },
    {
      name: 'Macro_Dial',
      scene_name: 'Studio_Main',
      camera_name: 'Cam_Macro_100mm',
      view_layer: 'Beauty',
      frame_start: 1,
      frame_end: 1,
      frame_step: 1,
      samples: 512,
    },
  ]);

  const sortedJobs = useMemo(() => {
    const filtered =
      stateFilter === 'ALL' ? jobs : jobs.filter((j) => j.state === stateFilter);
    return [...filtered].sort((a, b) => {
      if (a.state === 'RUNNING' && b.state !== 'RUNNING') return -1;
      if (b.state === 'RUNNING' && a.state !== 'RUNNING') return 1;
      if (b.priority !== a.priority) return b.priority - a.priority;
      return new Date(b.created_at).getTime() - new Date(a.created_at).getTime();
    });
  }, [jobs, stateFilter]);

  const selectedJob = useMemo(
    () => jobs.find((j) => j.job_id === selectedJobId) ?? sortedJobs[0] ?? null,
    [jobs, selectedJobId, sortedJobs],
  );

  useEffect(() => {
    setDetailError(null);
    if (!selectedJob) {
      setTasks([]);
      setArtifacts([]);
      return;
    }
    let cancelled = false;
    void api
      .getJob(selectedJob.job_id)
      .then((res) => {
        if (!cancelled) {
          setTasks(res.data.tasks);
          setArtifacts(res.data.artifacts);
        }
      })
      .catch((err) => {
        if (!cancelled) {
          setDetailError(errorMessage(err));
          setTasks([]);
          setArtifacts([]);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [selectedJob?.job_id, selectedJob?.updated_at]);

  useEffect(() => {
    const canvas = previewCanvasRef.current;
    if (!demoMode || !canvas || !selectedJob) return;
    const ctx = canvas.getContext('2d');
    if (!ctx) return;

    const w = 480;
    const h = 270;
    canvas.width = w;
    canvas.height = h;
    const rawBuf = synthesizeDemoRFVFFrame({
      epoch: 1,
      rev: BigInt(selectedJob.spec.seed || 1),
      samplesDone: Math.max(4, selectedJob.completed_samples || 16),
      samplesTarget: Math.max(16, selectedJob.total_samples || 128),
      width: w,
      height: h,
      yawDeg: (selectedJob.priority * 3) % 360,
      pitchDeg: 14,
      lensMm: 68,
      worldStrength: 1.05,
      keyEnergy: 120,
      denoise: selectedJob.spec.denoise_policy !== 'RAW_ONLY',
      elapsedMs: 120,
    });
    const frame = parseRFVFFrame(rawBuf);
    const imgData = new ImageData(new Uint8ClampedArray(frame.payload), w, h);
    ctx.putImageData(imgData, 0, 0);
  }, [selectedJob, demoMode]);

  const kpis = useMemo(() => {
    const running = jobs.filter((j) => j.state === 'RUNNING').length;
    const queued = jobs.filter((j) => j.state === 'QUEUED').length;
    const mergingOrPaused = jobs.filter((j) => j.state === 'MERGING' || j.state === 'PAUSED').length;
    const completed = jobs.filter((j) => j.state === 'COMPLETED').length;
    return { running, queued, mergingOrPaused, completed };
  }, [jobs]);

  const runJobAction = async (fn: () => Promise<unknown>, message: string) => {
    setActionBusy(true);
    setNotice(null);
    setActionError(null);
    try {
      await fn();
      await onRefresh();
      setNotice(message);
    } catch (err) {
      setActionError(errorMessage(err));
    } finally {
      setActionBusy(false);
    }
  };

  const handleSubmitForm = async (e: React.FormEvent) => {
    e.preventDefault();
    const baseJob: CreateJobRequest = {
      name: formName.trim() || 'Untitled_Render',
      mode: formJobMode,
      engine: formEngine,
      fidelity_tier: formFidelity,
      finalizer_profile: formFinalizer,
      priority: formPriority,
      blender_version: formBlenderVersion,
      manifest_hash: formManifestHash.trim(),
      min_vram_mb: formMinVram,
      requires_osl: formRequiresOsl,
      spec: {
        scene_name: formScene,
        camera_name: formCamera,
        view_layer: formViewLayer,
        frame_start: formFrameStart,
        frame_end: Math.max(formFrameStart, formFrameEnd),
        frame_step: 1,
        resolution_x: formResX,
        resolution_y: formResY,
        samples: formSamples,
        seed: formSeed,
        sampling_pattern: 'SOBOL_BURLEY',
        output_format: formOutputFormat,
        denoise_policy: formDenoisePolicy,
        has_cryptomatte: formHasCrypto,
        has_compositor: true,
        prefer_cluster: formJobMode !== 'STILL_SINGLE',
        slice_samples: Math.max(16, Math.round(formSamples / 4)),
      },
    };

    setActionBusy(true);
    setNotice(null);
    setActionError(null);
    try {
      if (submitMode === 'single') {
        const res = await api.createJob(baseJob);
        setSelectedJobId(res.data.job_id);
        setNotice(`Submitted job ${res.data.name}`);
      } else {
        const req: CreateRenderSetRequest = {
          name: formName.trim() || 'Studio_RenderSet',
          base_job: baseJob,
          variants,
        };
        const res = await api.createRenderSet(req);
        if (res.data[0]) setSelectedJobId(res.data[0].job_id);
        setNotice(`Submitted Render Set (${res.data.length} variant jobs)`);
      }
      await onRefresh();
      setDrawerOpen(false);
    } catch (err) {
      setActionError(errorMessage(err));
    } finally {
      setActionBusy(false);
    }
  };

  const sliceTasks = useMemo(
    () => tasks.filter((t) => t.kind === 'RENDER_SAMPLE_RANGE' || t.kind === 'RENDER_FRAME'),
    [tasks],
  );

  return (
    <>
      <div className="kpi-grid">
        <div className="kpi-card">
          <div className="kpi-label">Running Jobs</div>
          <div className="kpi-value" style={{ color: 'var(--accent-cyan)' }}>
            {kpis.running}
          </div>
          <div className="kpi-sub">Active distributed slices</div>
        </div>
        <div className="kpi-card">
          <div className="kpi-label">Queued</div>
          <div className="kpi-value">{kpis.queued}</div>
          <div className="kpi-sub">Priority + fair-share queue</div>
        </div>
        <div className="kpi-card">
          <div className="kpi-label">Merging / Paused</div>
          <div className="kpi-value">{kpis.mergingOrPaused}</div>
          <div className="kpi-sub">OIIO FP64 / held jobs</div>
        </div>
        <div className="kpi-card">
          <div className="kpi-label">Completed</div>
          <div className="kpi-value" style={{ color: 'var(--status-green)' }}>
            {kpis.completed}
          </div>
          <div className="kpi-sub">Atomic artifacts pinned</div>
        </div>
      </div>

      <div className="toolbar">
        <div className="toolbar-group">
          {(['ALL', 'RUNNING', 'QUEUED', 'PAUSED', 'MERGING', 'COMPLETED', 'FAILED'] as const).map(
            (st) => (
              <button
                key={st}
                type="button"
                className={`chip-tab${stateFilter === st ? ' active' : ''}`}
                onClick={() => setStateFilter(st)}
              >
                {st}
              </button>
            ),
          )}
        </div>
        <div className="toolbar-group">
          {notice && <span className="badge badge-green">{notice}</span>}
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => {
              setActionError(null);
              setSubmitMode('single');
              setDrawerOpen(true);
            }}
          >
            <PlusIcon size={14} />
            Submit Job / Render Set
          </button>
        </div>
      </div>

      {detailError && <div className="api-error" role="alert">{detailError}</div>}
      {!drawerOpen && actionError && <div className="api-error" role="alert">{actionError}</div>}
      <div className="jobs-layout">
        {/* Left: Priority Queue List */}
        <div className="job-row-list">
          {sortedJobs.map((job) => {
            const isSelected = selectedJob?.job_id === job.job_id;
            return (
              <div
                key={job.job_id}
                role="button"
                tabIndex={0}
                className={`job-card${isSelected ? ' selected' : ''}`}
                onClick={() => setSelectedJobId(job.job_id)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' || e.key === ' ') {
                    e.preventDefault();
                    setSelectedJobId(job.job_id);
                  }
                }}
              >
                <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'flex-start', gap: 8 }}>
                  <div>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 7, flexWrap: 'wrap' }}>
                      <span className="badge badge-amber mono">P{job.priority}</span>
                      <span style={{ fontWeight: 650, fontSize: 13.5, color: 'var(--text-primary)' }}>
                        {job.name}
                      </span>
                      {job.render_set_id && (
                        <span className="badge badge-purple mono">{job.render_set_id}</span>
                      )}
                    </div>
                    <div className="mono" style={{ fontSize: 11, color: 'var(--text-muted)', marginTop: 3 }}>
                      {job.job_id} · Blender {job.blender_version} · {job.spec.resolution_x}×
                      {job.spec.resolution_y} · {job.spec.camera_name || 'ActiveCam'}
                    </div>
                  </div>
                  <span className={`badge ${jobStateBadge(job.state)}`}>
                    <span className="badge-dot" />
                    {job.state}
                  </span>
                </div>

                <div className="badge-row">
                  <span className="badge badge-slate mono">{job.mode}</span>
                  <span className="badge badge-cyan mono">{job.engine}</span>
                  <span className="badge badge-slate mono">{job.fidelity_tier}</span>
                  <span className="badge badge-slate mono">{job.finalizer_profile}</span>
                  {job.degrade_notes?.length > 0 && (
                    <span className="badge badge-yellow">
                      <AlertIcon size={11} />
                      {job.degrade_notes?.length} Pre-Flight
                    </span>
                  )}
                </div>

                <div style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
                  <div className="vram-bar-track">
                    <div
                      className="vram-bar-fill"
                      style={{
                        width: `${Math.min(100, Math.max(0, job.progress_pct)).toFixed(1)}%`,
                        background:
                          job.state === 'COMPLETED'
                            ? 'var(--status-green)'
                            : job.state === 'FAILED'
                              ? 'var(--status-red)'
                              : undefined,
                      }}
                    />
                  </div>
                  <div className="vram-caption mono">
                    <span>
                      {job.total_frames > 1
                        ? `Frames ${job.completed_frames}/${job.total_frames}`
                        : `Samples ${job.completed_samples}/${job.total_samples} spp`}
                    </span>
                    <span>{job.progress_pct.toFixed(1)}%</span>
                  </div>
                </div>
              </div>
            );
          })}
          {sortedJobs.length === 0 && (
            <div className="panel">
              <div className="panel-body" style={{ color: 'var(--text-muted)', textAlign: 'center', padding: 28 }}>
                No jobs match filter <span className="mono">{stateFilter}</span>.
              </div>
            </div>
          )}
        </div>

        {/* Right: Job Inspector */}
        {selectedJob && (
          <div className="panel">
            <div className="panel-header">
              <div>
                <h3 className="panel-title">{selectedJob.name}</h3>
                <div className="mono" style={{ fontSize: 11, color: 'var(--text-muted)', marginTop: 2 }}>
                  Manifest {selectedJob.manifest_hash.slice(0, 16)}… · Seed {selectedJob.spec.seed} ·{' '}
                  {selectedJob.spec.sampling_pattern || 'SOBOL_BURLEY'}
                </div>
              </div>
              <div className="toolbar-group">
                {(selectedJob.state === 'RUNNING' || selectedJob.state === 'QUEUED') && (
                  <button
                    type="button"
                    className="btn btn-sm"
                    disabled={actionBusy}
                    onClick={() =>
                      void runJobAction(
                        () => api.pauseJob(selectedJob.job_id, 'GRACEFUL'),
                        `Paused ${selectedJob.job_id}`,
                      )
                    }
                  >
                    <PauseIcon size={11} />
                    Pause
                  </button>
                )}
                {selectedJob.state === 'PAUSED' && (
                  <button
                    type="button"
                    className="btn btn-cyan btn-sm"
                    disabled={actionBusy}
                    onClick={() =>
                      void runJobAction(
                        () => api.resumeJob(selectedJob.job_id),
                        `Resumed ${selectedJob.job_id}`,
                      )
                    }
                  >
                    <PlayIcon size={11} />
                    Resume
                  </button>
                )}
                {selectedJob.state !== 'COMPLETED' && selectedJob.state !== 'CANCELED' && (
                  <button
                    type="button"
                    className="btn btn-danger btn-sm"
                    disabled={actionBusy}
                    onClick={() =>
                      void runJobAction(
                        () => api.cancelJob(selectedJob.job_id),
                        `Canceled ${selectedJob.job_id}`,
                      )
                    }
                  >
                    Cancel
                  </button>
                )}
              </div>
            </div>

            <div className="panel-body" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
              {/* Progressive Preview */}
              <div className="preview-frame">
                {demoMode ? (
                  <canvas ref={previewCanvasRef} />
                ) : selectedJob.latest_preview_artifact ? (
                  <JobPreview
                    key={JSON.stringify([selectedJob.job_id, selectedJob.latest_preview_artifact, selectedJob.updated_at])}
                    jobId={selectedJob.job_id}
                    name={selectedJob.latest_preview_artifact}
                  />
                ) : (
                  <span>No preview available</span>
                )}
                <div className="viewport-hud-top-left">
                  <span className="hud-pill">
                    <span className="hud-pill-label">Preview</span>
                    {selectedJob.completed_samples}/{selectedJob.total_samples} spp
                  </span>
                  <span className="hud-pill">
                    {selectedJob.spec.resolution_x}×{selectedJob.spec.resolution_y}
                  </span>
                </div>
                <div className="viewport-hud-top-right">
                  <span className="hud-pill">{selectedJob.spec.denoise_policy}</span>
                </div>
              </div>

              {/* Pre-Flight Degradation Notices */}
              {selectedJob.degrade_notes?.length > 0 && (
                <div className="degrade-box">
                  <div style={{ display: 'flex', alignItems: 'center', gap: 6, fontWeight: 650 }}>
                    <AlertIcon size={14} />
                    Pre-Flight Gate Notices
                  </div>
                  {selectedJob.degrade_notes.map((note, idx) => (
                    <div key={idx} style={{ paddingLeft: 20 }}>
                      • {note}
                    </div>
                  ))}
                </div>
              )}

              {/* Sample-Range Slice Progress */}
              <div>
                <div
                  style={{
                    display: 'flex',
                    justifyContent: 'space-between',
                    alignItems: 'center',
                    marginBottom: 6,
                    fontSize: 12,
                  }}
                >
                  <span style={{ fontWeight: 600 }}>Sample-Range Slice Distribution</span>
                  <span className="mono" style={{ fontSize: 11, color: 'var(--text-muted)' }}>
                    Scout Peak VRAM: {selectedJob.scout_peak_vram_mb} MB · Min: {selectedJob.min_vram_mb} MB
                  </span>
                </div>

                {sliceTasks.length > 0 ? (
                  <>
                    <div className="slice-bar" aria-label="Sample-range slices">
                      {sliceTasks.map((t) => (
                        <div
                          key={t.task_id}
                          className={`slice-segment ${t.state}`}
                          title={`${t.task_id}: [${t.sample_start}..${t.sample_start + t.sample_count}) · ${t.state} · ${t.assigned_worker_id || 'unassigned'}`}
                        />
                      ))}
                    </div>
                    <div style={{ overflowX: 'auto', marginTop: 8 }}>
                      <table className="data-table">
                        <thead>
                          <tr>
                            <th>Task</th>
                            <th>Range</th>
                            <th>Worker</th>
                            <th>Lease</th>
                            <th>Speed</th>
                            <th>State</th>
                          </tr>
                        </thead>
                        <tbody className="mono">
                          {tasks.map((t) => (
                            <tr key={t.task_id}>
                              <td>{t.kind === 'RENDER_SAMPLE_RANGE' ? `Slice #${t.seq_index}` : t.kind}</td>
                              <td>
                                [{t.sample_start}, {t.sample_start + t.sample_count})
                              </td>
                              <td>{t.assigned_worker_id || '—'}</td>
                              <td>g{t.lease_generation}</td>
                              <td>{t.samples_per_sec > 0 ? `${t.samples_per_sec.toFixed(1)}/s` : '—'}</td>
                              <td>
                                <span className={`badge ${jobStateBadge(t.state as JobState)}`}>
                                  {t.state}
                                </span>
                              </td>
                            </tr>
                          ))}
                        </tbody>
                      </table>
                    </div>
                  </>
                ) : (
                  <div className="mono" style={{ fontSize: 11.5, color: 'var(--text-muted)' }}>
                    {selectedJob.total_frames > 1
                      ? `Frame pool: ${selectedJob.completed_frames} / ${selectedJob.total_frames} frames completed.`
                      : `Single-node task: ${selectedJob.completed_samples} / ${selectedJob.total_samples} spp.`}
                  </div>
                )}
              </div>

              {/* Artifacts */}
              <div>
                <div style={{ fontWeight: 600, fontSize: 12, marginBottom: 6 }}>
                  Artifacts ({artifacts.length})
                </div>
                {artifacts.length > 0 ? (
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    {artifacts.map((art) => (
                      <div
                        key={art.artifact_id}
                        style={{
                          display: 'flex',
                          alignItems: 'center',
                          justifyContent: 'space-between',
                          gap: 8,
                          padding: '7px 10px',
                          background: 'var(--bg-inset)',
                          border: '1px solid var(--border-subtle)',
                          borderRadius: 'var(--radius-sm)',
                        }}
                      >
                        <div style={{ minWidth: 0 }}>
                          <div className="mono" style={{ fontSize: 12, color: 'var(--text-primary)' }}>
                            {art.name}
                          </div>
                          <div className="mono" style={{ fontSize: 10.5, color: 'var(--text-muted)' }}>
                            {art.kind} · {formatBytes(art.size_bytes)}
                            {art.samples_accumulated ? ` · ${art.samples_accumulated} spp` : ''}
                          </div>
                        </div>
                        <button
                          type="button"
                          className="btn btn-sm"
                          onClick={() => void runJobAction(() => api.downloadArtifact(selectedJob.job_id, art.name), 'Artifact downloaded')}
                        >
                          <DownloadIcon size={12} />
                          Download
                        </button>
                      </div>
                    ))}
                  </div>
                ) : (
                  <div style={{ fontSize: 11.5, color: 'var(--text-muted)' }}>
                    Artifacts appear once slices or final merges publish to CAS.
                  </div>
                )}
              </div>
            </div>
          </div>
        )}
      </div>

      {/* Job & Render Set Submission Drawer */}
      {drawerOpen && (
        <div className="overlay-backdrop" onClick={() => setDrawerOpen(false)}>
          <div className="drawer" onClick={(e) => e.stopPropagation()}>
            <div className="panel-header">
              <div className="toolbar-group">
                <h3 className="panel-title">Submit Render Workload</h3>
                <button
                  type="button"
                  className={`chip-tab${submitMode === 'single' ? ' active' : ''}`}
                  onClick={() => setSubmitMode('single')}
                >
                  Single Job
                </button>
                <button
                  type="button"
                  className={`chip-tab${submitMode === 'renderset' ? ' active' : ''}`}
                  onClick={() => setSubmitMode('renderset')}
                >
                  Render Set Matrix
                </button>
              </div>
              <button type="button" className="btn btn-ghost btn-sm" onClick={() => setDrawerOpen(false)}>
                Close
              </button>
            </div>

            <form
              onSubmit={(e) => void handleSubmitForm(e)}
              style={{ display: 'flex', flexDirection: 'column', flex: 1, minHeight: 0 }}
            >
              {actionError && <div className="api-error" role="alert">{actionError}</div>}
              <div className="drawer-body">
                <label className="field-label">
                  {submitMode === 'single' ? 'Job Name' : 'Render Set Name'}
                  <input
                    type="text"
                    className="input"
                    required
                    value={formName}
                    onChange={(e) => setFormName(e.target.value)}
                  />
                </label>

                <div className="form-grid-2">
                  <label className="field-label">
                    Execution Mode
                    <select
                      className="select"
                      value={formJobMode}
                      onChange={(e) => setFormJobMode(e.target.value as JobMode)}
                    >
                      <option value="STILL_CLUSTER_CYCLES">STILL_CLUSTER_CYCLES (Sample-Range)</option>
                      <option value="STILL_SINGLE">STILL_SINGLE</option>
                      <option value="ANIMATION_POOL">ANIMATION_POOL</option>
                    </select>
                  </label>
                  <label className="field-label">
                    Render Engine
                    <select
                      className="select"
                      value={formEngine}
                      onChange={(e) => setFormEngine(e.target.value as RenderEngine)}
                    >
                      <option value="CYCLES">CYCLES</option>
                      <option value="BLENDER_EEVEE">BLENDER_EEVEE</option>
                    </select>
                  </label>
                </div>

                <div className="form-grid-3">
                  <label className="field-label">
                    Fidelity Tier
                    <select
                      className="select"
                      value={formFidelity}
                      onChange={(e) => setFormFidelity(e.target.value as FidelityTier)}
                    >
                      <option value="VISUAL">VISUAL (Cross-GPU)</option>
                      <option value="STRICT">STRICT (Same Affinity)</option>
                      <option value="REFERENCE">REFERENCE (Single Node)</option>
                      <option value="PREVIEW">PREVIEW</option>
                    </select>
                  </label>
                  <label className="field-label">
                    Finalizer Profile
                    <select
                      className="select"
                      value={formFinalizer}
                      onChange={(e) => setFormFinalizer(e.target.value as FinalizerProfile)}
                    >
                      <option value="REPLAY_VERIFIED">REPLAY_VERIFIED</option>
                      <option value="NATIVE">NATIVE</option>
                      <option value="LINEAR_MASTER">LINEAR_MASTER</option>
                    </select>
                  </label>
                  <label className="field-label">
                    Blender Version
                    <select
                      className="select mono"
                      value={formBlenderVersion}
                      onChange={(e) => setFormBlenderVersion(e.target.value)}
                    >
                      <option value="5.3.1">5.3.1</option>
                      <option value="5.2.0">5.2.0</option>
                      <option value="4.5.3">4.5.3</option>
                    </select>
                  </label>
                </div>

                <label className="field-label">
                  Priority ({formPriority} / 100)
                  <input
                    type="range"
                    min={0}
                    max={100}
                    value={formPriority}
                    onChange={(e) => setFormPriority(Number(e.target.value))}
                  />
                </label>

                <label className="field-label">
                  CAS Manifest SHA-256
                  <input
                    type="text"
                    className="input mono"
                    required
                    pattern="[a-f0-9]{64}"
                    minLength={64}
                    maxLength={64}
                    value={formManifestHash}
                    onChange={(e) => setFormManifestHash(e.target.value)}
                  />
                </label>

                <div className="form-grid-3">
                  <label className="field-label">
                    Scene
                    <input
                      type="text"
                      className="input"
                      value={formScene}
                      onChange={(e) => setFormScene(e.target.value)}
                    />
                  </label>
                  <label className="field-label">
                    Camera
                    <input
                      type="text"
                      className="input"
                      value={formCamera}
                      onChange={(e) => setFormCamera(e.target.value)}
                    />
                  </label>
                  <label className="field-label">
                    View Layer
                    <input
                      type="text"
                      className="input"
                      value={formViewLayer}
                      onChange={(e) => setFormViewLayer(e.target.value)}
                    />
                  </label>
                </div>

                <div className="form-grid-3">
                  <label className="field-label">
                    Width
                    <input
                      type="number"
                      className="input mono"
                      min={64}
                      value={formResX}
                      onChange={(e) => setFormResX(Number(e.target.value))}
                    />
                  </label>
                  <label className="field-label">
                    Height
                    <input
                      type="number"
                      className="input mono"
                      min={64}
                      value={formResY}
                      onChange={(e) => setFormResY(Number(e.target.value))}
                    />
                  </label>
                  <label className="field-label">
                    Samples
                    <input
                      type="number"
                      className="input mono"
                      min={1}
                      value={formSamples}
                      onChange={(e) => setFormSamples(Number(e.target.value))}
                    />
                  </label>
                </div>

                <div className="form-grid-3">
                  <label className="field-label">
                    Frame Start
                    <input
                      type="number"
                      className="input mono"
                      value={formFrameStart}
                      onChange={(e) => setFormFrameStart(Number(e.target.value))}
                    />
                  </label>
                  <label className="field-label">
                    Frame End
                    <input
                      type="number"
                      className="input mono"
                      value={formFrameEnd}
                      onChange={(e) => setFormFrameEnd(Number(e.target.value))}
                    />
                  </label>
                  <label className="field-label">
                    Seed
                    <input
                      type="number"
                      className="input mono"
                      value={formSeed}
                      onChange={(e) => setFormSeed(Number(e.target.value))}
                    />
                  </label>
                </div>

                <div className="form-grid-3">
                  <label className="field-label">
                    Output Format
                    <select
                      className="select mono"
                      value={formOutputFormat}
                      onChange={(e) => setFormOutputFormat(e.target.value)}
                    >
                      <option value="OPEN_EXR_MULTILAYER">OPEN_EXR_MULTILAYER</option>
                      <option value="OPEN_EXR">OPEN_EXR</option>
                      <option value="PNG">PNG</option>
                      <option value="WEBP">WEBP</option>
                    </select>
                  </label>
                  <label className="field-label">
                    Denoise Policy
                    <select
                      className="select mono"
                      value={formDenoisePolicy}
                      onChange={(e) => setFormDenoisePolicy(e.target.value)}
                    >
                      <option value="UNIFIED_OIDN">UNIFIED_OIDN</option>
                      <option value="PRESERVE_SCENE">PRESERVE_SCENE</option>
                      <option value="RAW_ONLY">RAW_ONLY</option>
                    </select>
                  </label>
                  <label className="field-label">
                    Min VRAM (MB)
                    <input
                      type="number"
                      className="input mono"
                      step={1024}
                      min={0}
                      value={formMinVram}
                      onChange={(e) => setFormMinVram(Number(e.target.value))}
                    />
                  </label>
                </div>

                <div className="toolbar-group" style={{ gap: 16 }}>
                  <label style={{ display: 'inline-flex', alignItems: 'center', gap: 6, fontSize: 12 }}>
                    <input
                      type="checkbox"
                      checked={formHasCrypto}
                      onChange={(e) => setFormHasCrypto(e.target.checked)}
                    />
                    Has Strict Cryptomatte (Pre-Flight fallback check)
                  </label>
                  <label style={{ display: 'inline-flex', alignItems: 'center', gap: 6, fontSize: 12 }}>
                    <input
                      type="checkbox"
                      checked={formRequiresOsl}
                      onChange={(e) => setFormRequiresOsl(e.target.checked)}
                    />
                    Requires OSL (excludes Metal nodes)
                  </label>
                </div>

                {submitMode === 'renderset' && (
                  <div
                    style={{
                      borderTop: '1px solid var(--border-subtle)',
                      paddingTop: 12,
                      display: 'flex',
                      flexDirection: 'column',
                      gap: 8,
                    }}
                  >
                    <div className="toolbar">
                      <span style={{ fontWeight: 600, fontSize: 12 }}>
                        Render Set Variants ({variants.length})
                      </span>
                      <button
                        type="button"
                        className="btn btn-sm"
                        onClick={() =>
                          setVariants((prev) => [
                            ...prev,
                            {
                              name: `Variant_${prev.length + 1}`,
                              scene_name: formScene,
                              camera_name: `Cam_0${prev.length + 1}`,
                              view_layer: formViewLayer,
                              frame_start: formFrameStart,
                              frame_end: formFrameEnd,
                              frame_step: 1,
                              samples: formSamples,
                            },
                          ])
                        }
                      >
                        <PlusIcon size={12} />
                        Add Variant
                      </button>
                    </div>
                    {variants.map((v, idx) => (
                      <div
                        key={idx}
                        className="form-grid-3"
                        style={{
                          padding: 8,
                          background: 'var(--bg-inset)',
                          border: '1px solid var(--border-subtle)',
                          borderRadius: 'var(--radius-sm)',
                        }}
                      >
                        <input
                          type="text"
                          className="input"
                          value={v.name}
                          placeholder="Variant Name"
                          onChange={(e) =>
                            setVariants((prev) =>
                              prev.map((item, i) => (i === idx ? { ...item, name: e.target.value } : item)),
                            )
                          }
                        />
                        <input
                          type="text"
                          className="input"
                          value={v.camera_name}
                          placeholder="Camera"
                          onChange={(e) =>
                            setVariants((prev) =>
                              prev.map((item, i) =>
                                i === idx ? { ...item, camera_name: e.target.value } : item,
                              ),
                            )
                          }
                        />
                        <div style={{ display: 'flex', gap: 6 }}>
                          <input
                            type="text"
                            className="input"
                            style={{ flex: 1, minWidth: 0 }}
                            value={v.view_layer}
                            placeholder="ViewLayer"
                            onChange={(e) =>
                              setVariants((prev) =>
                                prev.map((item, i) =>
                                  i === idx ? { ...item, view_layer: e.target.value } : item,
                                ),
                              )
                            }
                          />
                          {variants.length > 1 && (
                            <button
                              type="button"
                              className="btn btn-danger btn-sm"
                              onClick={() => setVariants((prev) => prev.filter((_, i) => i !== idx))}
                            >
                              ×
                            </button>
                          )}
                        </div>
                      </div>
                    ))}
                  </div>
                )}
              </div>

              <div className="drawer-footer">
                <button type="button" className="btn" onClick={() => setDrawerOpen(false)}>
                  Cancel
                </button>
                <button type="submit" className="btn btn-primary" disabled={actionBusy}>
                  {actionBusy
                    ? 'Submitting…'
                    : submitMode === 'single'
                      ? 'Submit Job to Queue'
                      : `Submit ${variants.length} Variants`}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </>
  );
};
