// SPDX-License-Identifier: Apache-2.0
import React, { useCallback, useEffect, useState } from 'react';
import { AdminView } from './components/AdminView';
import { AuthModal } from './components/AuthModal';
import {
  JobsIcon,
  KeyIcon,
  NodesIcon,
  RayFlockLogo,
  RefreshIcon,
  ShieldIcon,
  ViewportIcon,
} from './components/Icons';
import { JobsView } from './components/JobsView';
import { LiveViewportView } from './components/LiveViewportView';
import { NodesView } from './components/NodesView';
import { api, connectEventsWS, getStoredBaseUrl, getStoredToken } from './lib/api';
import type {
  AuditEvent,
  AuthTokenRecord,
  HealthResponse,
  Job,
  WarmSession,
  WorkerPolicy,
  WorkerRecord,
} from './lib/types';

type RoutePath = '/nodes' | '/jobs' | '/live' | '/admin';

const ROUTE_META: Record<RoutePath, { label: string; subtitle: string }> = {
  '/nodes': {
    label: 'Cluster Fleet',
    subtitle: 'Heterogeneous GPU workers, hardware telemetry & 7×24 policies',
  },
  '/jobs': {
    label: 'Render Queue',
    subtitle: 'Sample-range Cycles slices, Render Sets & Pre-Flight gates',
  },
  '/live': {
    label: 'Live Viewport',
    subtitle: '36-byte big-endian RFVF stream & monotonic revision guard',
  },
  '/admin': {
    label: 'Security & Doctor',
    subtitle: 'Bearer token minting, pairing codes, audit log & diagnostics',
  },
};

function parseRoute(pathname: string): RoutePath {
  if (pathname.startsWith('/jobs')) return '/jobs';
  if (pathname.startsWith('/live')) return '/live';
  if (pathname.startsWith('/admin')) return '/admin';
  return '/nodes';
}

export const App: React.FC = () => {
  const [route, setRoute] = useState<RoutePath>(() => parseRoute(window.location.pathname));
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [workers, setWorkers] = useState<WorkerRecord[]>([]);
  const [jobs, setJobs] = useState<Job[]>([]);
  const [sessions, setSessions] = useState<WarmSession[]>([]);
  const [tokens, setTokens] = useState<AuthTokenRecord[]>([]);
  const [auditEvents, setAuditEvents] = useState<AuditEvent[]>(() => api.getDemoAuditEvents());
  const [demoMode, setDemoMode] = useState<boolean>(false);
  const [eventsWsConnected, setEventsWsConnected] = useState<boolean>(false);
  const [refreshing, setRefreshing] = useState<boolean>(false);
  const [authModalOpen, setAuthModalOpen] = useState<boolean>(false);
  const [focusedSessionId, setFocusedSessionId] = useState<string | null>(null);
  const [apiErrorBanner, setApiErrorBanner] = useState<string | null>(null);

  const navigate = useCallback((next: RoutePath) => {
    setRoute(next);
    if (window.location.pathname !== next) {
      window.history.pushState(null, '', next);
    }
  }, []);

  useEffect(() => {
    if (window.location.pathname === '/' || window.location.pathname === '') {
      window.history.replaceState(null, '', '/nodes');
    }
    const onPop = () => setRoute(parseRoute(window.location.pathname));
    window.addEventListener('popstate', onPop);
    return () => window.removeEventListener('popstate', onPop);
  }, []);

  const refreshAll = useCallback(async () => {
    setRefreshing(true);
    try {
      const [hRes, nRes, jRes, sRes, tRes] = await Promise.all([
        api.getHealth(),
        api.listNodes(),
        api.listJobs(),
        api.listSessions(),
        api.listTokens(),
      ]);
      const isDemo =
        hRes.demoMode || nRes.demoMode || jRes.demoMode || sRes.demoMode || tRes.demoMode;
      setDemoMode(isDemo);
      setHealth(hRes.data);
      setWorkers(nRes.data);
      setJobs(jRes.data);
      setSessions(sRes.data);
      setTokens(tRes.data);
      if (isDemo) {
        setAuditEvents(api.getDemoAuditEvents());
      }
      setApiErrorBanner(null);
    } catch (err) {
      setApiErrorBanner(err instanceof Error ? err.message : 'Control plane request failed');
    } finally {
      setRefreshing(false);
    }
  }, []);

  useEffect(() => {
    void refreshAll();
    const timer = window.setInterval(() => {
      void refreshAll();
    }, 5000);
    return () => window.clearInterval(timer);
  }, [refreshAll]);

  useEffect(() => {
    if (demoMode) {
      setEventsWsConnected(false);
      return;
    }
    const disconnect = connectEventsWS({
      onOpen: () => setEventsWsConnected(true),
      onClose: () => setEventsWsConnected(false),
      onError: () => setEventsWsConnected(false),
      onEvent: (ev) => {
        setAuditEvents((prev) => [ev, ...prev].slice(0, 200));
      },
    });
    return disconnect;
  }, [demoMode]);

  const handleUpdateWorkerPolicy = useCallback(
    async (workerId: string, policy: WorkerPolicy) => {
      const res = await api.updateNodePolicy(workerId, policy);
      setWorkers((prev) => prev.map((w) => (w.worker_id === workerId ? res.data : w)));
      if (res.demoMode) {
        setAuditEvents(api.getDemoAuditEvents());
      }
    },
    [],
  );

  const handleJumpToSession = useCallback(
    (sessionId: string) => {
      setFocusedSessionId(sessionId);
      navigate('/live');
    },
    [navigate],
  );

  const readyWorkersCount = workers.filter((w) => w.status === 'ready').length;
  const activeJobsCount = jobs.filter((j) => j.state === 'RUNNING' || j.state === 'QUEUED').length;
  const activeSessionsCount = sessions.filter(
    (s) => s.state !== 'CLOSED' && s.state !== 'EXPIRED',
  ).length;
  const hasToken = Boolean(getStoredToken());
  const configuredHost = getStoredBaseUrl() || window.location.host || 'same-origin';

  return (
    <div className="app-shell">
      <aside className="sidebar">
        <div className="brand-header">
          <div className="brand-mark">
            <RayFlockLogo size={18} />
          </div>
          <div>
            <div className="brand-title">RayFlock</div>
            <div className="brand-subtitle">Render Monitor</div>
          </div>
        </div>

        <div>
          <div className="nav-section-label">Control Plane</div>
          <nav className="nav-list" aria-label="Main navigation">
            <button
              type="button"
              className={`nav-item${route === '/nodes' ? ' active' : ''}`}
              onClick={() => navigate('/nodes')}
            >
              <span className="nav-item-left">
                <NodesIcon />
                Cluster Fleet
              </span>
              <span className="nav-badge">
                {readyWorkersCount}/{workers.length}
              </span>
            </button>

            <button
              type="button"
              className={`nav-item${route === '/jobs' ? ' active' : ''}`}
              onClick={() => navigate('/jobs')}
            >
              <span className="nav-item-left">
                <JobsIcon />
                Render Queue
              </span>
              <span className="nav-badge">{activeJobsCount}</span>
            </button>

            <button
              type="button"
              className={`nav-item${route === '/live' ? ' active' : ''}`}
              onClick={() => navigate('/live')}
            >
              <span className="nav-item-left">
                <ViewportIcon />
                Live Viewport
              </span>
              <span className="nav-badge">{activeSessionsCount}</span>
            </button>

            <button
              type="button"
              className={`nav-item${route === '/admin' ? ' active' : ''}`}
              onClick={() => navigate('/admin')}
            >
              <span className="nav-item-left">
                <ShieldIcon />
                Security &amp; Doctor
              </span>
            </button>
          </nav>
        </div>

        <div className="sidebar-footer">
          <div className="connection-card">
            <div className="connection-card-row">
              <span style={{ color: 'var(--text-muted)' }}>Manager</span>
              <span className={`badge ${demoMode ? 'badge-yellow' : 'badge-green'}`}>
                <span className="badge-dot" />
                {demoMode ? 'DEMO' : 'ONLINE'}
              </span>
            </div>
            <div className="mono" style={{ fontSize: 10.5, color: 'var(--text-secondary)', wordBreak: 'break-all' }}>
              {configuredHost}
            </div>
            <div className="connection-card-row">
              <span style={{ color: 'var(--text-muted)' }}>Auth</span>
              <span className="mono" style={{ color: hasToken ? '#86efac' : 'var(--text-muted)' }}>
                {hasToken ? 'Bearer set' : 'No token'}
              </span>
            </div>
            <button
              type="button"
              className="btn btn-sm"
              style={{ width: '100%', marginTop: 2 }}
              onClick={() => setAuthModalOpen(true)}
            >
              <KeyIcon size={12} />
              Connection &amp; Token
            </button>
          </div>
        </div>
      </aside>

      <header className="topbar">
        <div className="topbar-left">
          <h1 className="topbar-title">{ROUTE_META[route].label}</h1>
          <span style={{ color: 'var(--border-strong)' }}>|</span>
          <span className="topbar-meta">{ROUTE_META[route].subtitle}</span>
        </div>

        <div className="topbar-right">
          <span className="badge badge-slate mono">
            {health?.version || 'v0.1.0-rc1'}
          </span>
          <button
            type="button"
            className="btn btn-sm"
            onClick={() => setAuthModalOpen(true)}
          >
            <KeyIcon size={12} />
            {hasToken ? 'Token' : 'Sign In'}
          </button>
          <button
            type="button"
            className="btn btn-sm"
            disabled={refreshing}
            onClick={() => void refreshAll()}
          >
            <RefreshIcon size={12} />
            {refreshing ? 'Syncing…' : 'Refresh'}
          </button>
        </div>
      </header>

      <main className="main-content">
        {demoMode && (
          <div className="demo-banner">
            <div>
              <strong>Offline Demo Fallback Active</strong> — Manager API unreachable at{' '}
              <span className="mono">{configuredHost}/api/v1/health</span>. Showing simulated
              Blackwell SFF + Apple Silicon fleet &amp; local RFVF loopback frames.
            </div>
            <button
              type="button"
              className="btn btn-sm"
              onClick={() => setAuthModalOpen(true)}
            >
              Configure Endpoint
            </button>
          </div>
        )}

        {apiErrorBanner && (
          <div
            className="demo-banner"
            style={{
              background: 'var(--status-red-soft)',
              borderColor: 'var(--status-red-border)',
              color: '#fca5a5',
            }}
          >
            <span>API Error: {apiErrorBanner}</span>
            <button type="button" className="btn btn-sm" onClick={() => setAuthModalOpen(true)}>
              Update Token
            </button>
          </div>
        )}

        {route === '/nodes' && (
          <NodesView
            workers={workers}
            onUpdatePolicy={handleUpdateWorkerPolicy}
            onJumpToSession={handleJumpToSession}
          />
        )}

        {route === '/jobs' && (
          <JobsView jobs={jobs} demoMode={demoMode} onRefresh={refreshAll} />
        )}

        {route === '/live' && (
          <LiveViewportView
            sessions={sessions}
            workers={workers}
            initialSessionId={focusedSessionId}
            demoMode={demoMode}
            onRefresh={refreshAll}
          />
        )}

        {route === '/admin' && (
          <AdminView
            health={health}
            tokens={tokens}
            auditEvents={auditEvents}
            eventsWsConnected={eventsWsConnected}
            onRefreshTokens={refreshAll}
          />
        )}
      </main>

      <AuthModal
        open={authModalOpen}
        onClose={() => setAuthModalOpen(false)}
        onSaved={() => void refreshAll()}
      />
    </div>
  );
};

export default App;
