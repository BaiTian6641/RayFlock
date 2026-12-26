// SPDX-License-Identifier: Apache-2.0
import React, { useMemo, useState } from 'react';
import { errorMessage, api } from '../lib/api';
import type {
  AuditEvent,
  AuthTokenRecord,
  CreateTokenResponse,
  HealthResponse,
} from '../lib/types';
import { DownloadIcon, KeyIcon, ShieldIcon } from './Icons';

interface AdminViewProps {
  health: HealthResponse | null;
  tokens: AuthTokenRecord[];
  auditEvents: AuditEvent[];
  eventsWsConnected: boolean;
  onRefreshTokens: () => Promise<void>;
}

const TTL_OPTIONS = [
  { label: '15 minutes', value: 900 },
  { label: '1 hour', value: 3600 },
  { label: '24 hours', value: 86400 },
  { label: '30 days', value: 86400 * 30 },
  { label: 'No expiry', value: 0 },
];

function formatUptime(sec?: number): string {
  if (!sec || sec < 0) return '—';
  const h = Math.floor(sec / 3600);
  const m = Math.floor((sec % 3600) / 60);
  return `${h}h ${m}m`;
}

function roleBadge(role: AuthTokenRecord['role']): string {
  switch (role) {
    case 'admin':
      return 'badge-red';
    case 'join':
      return 'badge-amber';
    case 'worker':
      return 'badge-cyan';
    case 'client':
    default:
      return 'badge-green';
  }
}

export const AdminView: React.FC<AdminViewProps> = ({
  health,
  tokens,
  auditEvents,
  eventsWsConnected,
  onRefreshTokens,
}) => {
  const [actionError, setActionError] = useState<string | null>(null);
  const [role, setRole] = useState<'admin' | 'client' | 'join'>('join');
  const [subjectId, setSubjectId] = useState('wrk-blackwell-new');
  const [ttlSeconds, setTtlSeconds] = useState<number>(3600);
  const [singleUse, setSingleUse] = useState<boolean>(true);
  const [minting, setMinting] = useState(false);
  const [minted, setMinted] = useState<CreateTokenResponse | null>(null);
  const [copiedKey, setCopiedKey] = useState<string | null>(null);

  const [doctorBusy, setDoctorBusy] = useState(false);
  const [doctorNotice, setDoctorNotice] = useState<string | null>(null);

  const [entityFilter, setEntityFilter] = useState<string>('all');
  const [eventSearch, setEventSearch] = useState<string>('');
  const [logPaused, setLogPaused] = useState<boolean>(false);
  const [frozenEvents, setFrozenEvents] = useState<AuditEvent[]>([]);

  const displayedEvents = useMemo(() => {
    const src = logPaused ? frozenEvents : auditEvents;
    const q = eventSearch.trim().toLowerCase();
    return src.filter((ev) => {
      if (entityFilter !== 'all' && ev.entity_type !== entityFilter) return false;
      if (!q) return true;
      return (
        ev.entity_id.toLowerCase().includes(q) ||
        ev.event_type.toLowerCase().includes(q) ||
        JSON.stringify(ev.payload).toLowerCase().includes(q)
      );
    });
  }, [auditEvents, frozenEvents, logPaused, entityFilter, eventSearch]);

  const handleMintToken = async (e: React.FormEvent) => {
    e.preventDefault();
    setMinting(true);
    setActionError(null);
    try {
      const res = await api.createToken({
        role,
        subject_id: subjectId.trim() || `${role}-subject`,
        single_use: role === 'join' ? true : singleUse,
        ttl_seconds: ttlSeconds,
      });
      setMinted(res.data);
      await onRefreshTokens();
    } catch (err) {
      setActionError(errorMessage(err));
    } finally {
      setMinting(false);
    }
  };

  const handleCopy = async (label: string, text: string) => {
    try {
      await navigator.clipboard.writeText(text);
      setCopiedKey(label);
      window.setTimeout(() => setCopiedKey(null), 2000);
    } catch {
      // clipboard unavailable
    }
  };

  const handleDownloadDoctor = async () => {
    setDoctorBusy(true);
    setDoctorNotice(null);
    setActionError(null);
    try {
      const res = await api.downloadDiagnosticsBundle();
      setDoctorNotice(
        res.demoMode
          ? `Exported demo diagnostics snapshot (${res.filename})`
          : `Downloaded redacted bundle (${res.filename})`,
      );
    } catch (err) {
      setActionError(errorMessage(err));
    } finally {
      setDoctorBusy(false);
    }
  };

  return (
    <>
      {actionError && <div role="alert" className="api-error">{actionError}</div>}
      <div className="admin-grid">
        {/* Left: Token Minting, Pairing Code & Active Tokens */}
        <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <div className="panel">
            <div className="panel-header">
              <h3 className="panel-title">
                <KeyIcon size={15} />
                Mint Authentication &amp; Join Tokens
              </h3>
              <span className="badge badge-slate mono">SHA-256 Opaque Bearer</span>
            </div>
            <form onSubmit={(e) => void handleMintToken(e)} className="panel-body" style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
              <div className="form-grid-3">
                <label className="field-label">
                  Token Role
                  <select
                    className="select"
                    value={role}
                    onChange={(e) => {
                      const next = e.target.value as 'admin' | 'client' | 'join';
                      setRole(next);
                      if (next === 'join') setSingleUse(true);
                    }}
                  >
                    <option value="join">join (Single-Use Worker Pairing)</option>
                    <option value="client">client (Blender / CLI / SDK)</option>
                    <option value="admin">admin (Full Control Plane)</option>
                  </select>
                </label>
                <label className="field-label">
                  Subject Identifier
                  <input
                    type="text"
                    className="input mono"
                    required
                    value={subjectId}
                    onChange={(e) => setSubjectId(e.target.value)}
                    placeholder="workstation-rtx-pro"
                  />
                </label>
                <label className="field-label">
                  Expiration TTL
                  <select
                    className="select"
                    value={ttlSeconds}
                    onChange={(e) => setTtlSeconds(Number(e.target.value))}
                  >
                    {TTL_OPTIONS.map((opt) => (
                      <option key={opt.value} value={opt.value}>
                        {opt.label}
                      </option>
                    ))}
                  </select>
                </label>
              </div>

              <div className="toolbar">
                <label style={{ display: 'inline-flex', alignItems: 'center', gap: 7, fontSize: 12 }}>
                  <input
                    type="checkbox"
                    checked={role === 'join' ? true : singleUse}
                    disabled={role === 'join'}
                    onChange={(e) => setSingleUse(e.target.checked)}
                  />
                  Single-use credential (auto-invalidated after exchange)
                </label>
                <button type="submit" className="btn btn-primary" disabled={minting}>
                  {minting ? 'Minting…' : `Mint ${role} Token`}
                </button>
              </div>

              {minted && (
                <div className="secret-reveal">
                  <div className="toolbar">
                    <strong style={{ color: '#86efac', fontSize: 12.5 }}>
                      Token Issued (plaintext shown once — store securely)
                    </strong>
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      onClick={() => setMinted(null)}
                    >
                      Dismiss
                    </button>
                  </div>

                  {minted.pairing_code && (
                    <div style={{ display: 'flex', alignItems: 'center', gap: 14, flexWrap: 'wrap' }}>
                      <div>
                        <div style={{ fontSize: 10.5, color: 'var(--text-muted)', textTransform: 'uppercase', marginBottom: 4 }}>
                          6-Digit Worker Pairing Code
                        </div>
                        <div className="pairing-code-box">{minted.pairing_code}</div>
                      </div>
                      <button
                        type="button"
                        className="btn btn-sm"
                        onClick={() => void handleCopy('pin', minted.pairing_code!)}
                      >
                        {copiedKey === 'pin' ? 'Copied PIN' : 'Copy Pairing Code'}
                      </button>
                    </div>
                  )}

                  <div>
                    <div style={{ fontSize: 10.5, color: 'var(--text-muted)', textTransform: 'uppercase', marginBottom: 4 }}>
                      Bearer Token ({minted.record.role})
                    </div>
                    <div style={{ display: 'flex', gap: 8, alignItems: 'center' }}>
                      <div className="code-block" style={{ flex: 1 }}>
                        {minted.token}
                      </div>
                      <button
                        type="button"
                        className="btn btn-sm"
                        onClick={() => void handleCopy('token', minted.token)}
                      >
                        {copiedKey === 'token' ? 'Copied!' : 'Copy'}
                      </button>
                    </div>
                  </div>

                  {minted.record.role === 'join' && (
                    <div>
                      <div style={{ fontSize: 10.5, color: 'var(--text-muted)', textTransform: 'uppercase', marginBottom: 4 }}>
                        Quick Worker Join Command
                      </div>
                      <div className="code-block">
                        rayflock worker --manager https://&lt;manager-host&gt;:8443 --join-token {minted.token}
                      </div>
                    </div>
                  )}
                </div>
              )}
            </form>
          </div>

          <div className="panel">
            <div className="panel-header">
              <h3 className="panel-title">Issued Credentials ({tokens.length})</h3>
              <span style={{ fontSize: 11, color: 'var(--text-muted)' }}>Only SHA-256 digests stored in SQLite</span>
            </div>
            <div style={{ overflowX: 'auto' }}>
              <table className="data-table">
                <thead>
                  <tr>
                    <th>Prefix</th>
                    <th>Role</th>
                    <th>Subject</th>
                    <th>State</th>
                    <th>Action</th>
                  </tr>
                </thead>
                <tbody>
                  {tokens.map((tok) => {
                    const isRevoked = Boolean(tok.revoked_at);
                    const isUsed = Boolean(tok.used_at);
                    return (
                      <tr key={tok.token_id}>
                        <td className="mono" style={{ color: 'var(--text-primary)' }}>
                          {tok.token_prefix}…
                        </td>
                        <td>
                          <span className={`badge ${roleBadge(tok.role)}`}>{tok.role}</span>
                        </td>
                        <td className="mono">{tok.subject_id}</td>
                        <td>
                          {isRevoked ? (
                            <span className="badge badge-red">REVOKED</span>
                          ) : isUsed ? (
                            <span className="badge badge-slate">CONSUMED</span>
                          ) : (
                            <span className="badge badge-green">ACTIVE</span>
                          )}
                        </td>
                        <td>
                          <button
                            type="button"
                            className="btn btn-danger btn-sm"
                            disabled={isRevoked}
                            onClick={async () => {
                              setActionError(null);
                              try {
                                await api.revokeToken(tok.token_id);
                                await onRefreshTokens();
                              } catch (err) {
                                setActionError(errorMessage(err));
                              }
                            }}
                          >
                            Revoke
                          </button>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          </div>
        </div>

        {/* Right: RayFlock Doctor & Live Audit Log */}
        <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <div className="panel">
            <div className="panel-header">
              <h3 className="panel-title">
                <ShieldIcon size={15} />
                RayFlock Doctor &amp; Diagnostics Bundle
              </h3>
              <span className="badge badge-green mono">Redacted Export</span>
            </div>
            <div className="panel-body" style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
              <div className="form-grid-2">
                <div className="kpi-card" style={{ background: 'var(--bg-inset)' }}>
                  <div className="kpi-label">Control Plane</div>
                  <div className="mono" style={{ fontSize: 13.5, fontWeight: 600 }}>
                    {health?.version || 'v0.1.0-rc1'} · {health?.status?.toUpperCase() || 'OK'}
                  </div>
                  <div className="kpi-sub mono">Uptime {formatUptime(health?.uptime_seconds)}</div>
                </div>
                <div className="kpi-card" style={{ background: 'var(--bg-inset)' }}>
                  <div className="kpi-label">Storage &amp; Discovery</div>
                  <div className="mono" style={{ fontSize: 13.5, fontWeight: 600 }}>
                    SQLite {health?.sqlite_wal === false ? 'Journal' : 'WAL Dual-Pool'}
                  </div>
                  <div className="kpi-sub mono">{health?.mdns_service || '_rayflock._tcp.local.'}</div>
                </div>
              </div>

              <div style={{ fontSize: 12, color: 'var(--text-secondary)' }}>
                Exports a scrubbed <span className="mono">.tar.gz</span> bundle matching{' '}
                <span className="mono">rayflock doctor</span>: strips bearer secrets, Ed25519 keys,
                and private host paths while preserving NVML Blackwell/ECC telemetry, Apple UMA
                pressure logs, Vulkan renderer checks, and recent task failure classes.
              </div>

              <div className="toolbar">
                <button
                  type="button"
                  className="btn btn-primary"
                  disabled={doctorBusy}
                  onClick={() => void handleDownloadDoctor()}
                >
                  <DownloadIcon size={14} />
                  {doctorBusy ? 'Packaging Redacted Bundle…' : 'Download Redacted Diagnostics Bundle'}
                </button>
                {doctorNotice && <span className="badge badge-green">{doctorNotice}</span>}
              </div>
            </div>
          </div>

          <div className="panel">
            <div className="panel-header">
              <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                <h3 className="panel-title">Live Audit &amp; Event Log</h3>
                <span className={`badge ${eventsWsConnected ? 'badge-green' : 'badge-slate'}`}>
                  <span className="badge-dot" />
                  {eventsWsConnected ? 'WS STREAM' : 'POLLING / LOCAL'}
                </span>
              </div>
              <button
                type="button"
                className={`btn btn-sm${logPaused ? ' btn-primary' : ''}`}
                onClick={() => {
                  if (!logPaused) {
                    setFrozenEvents(auditEvents);
                    setLogPaused(true);
                  } else {
                    setLogPaused(false);
                  }
                }}
              >
                {logPaused ? 'Resume Log' : 'Pause Scroll'}
              </button>
            </div>

            <div className="panel-body" style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
              <div className="toolbar">
                <div className="toolbar-group">
                  {['all', 'worker', 'job', 'task', 'session', 'token'].map((ent) => (
                    <button
                      key={ent}
                      type="button"
                      className={`chip-tab${entityFilter === ent ? ' active' : ''}`}
                      onClick={() => setEntityFilter(ent)}
                    >
                      {ent}
                    </button>
                  ))}
                </div>
                <input
                  type="search"
                  className="input"
                  style={{ width: 170 }}
                  placeholder="Search events…"
                  value={eventSearch}
                  onChange={(e) => setEventSearch(e.target.value)}
                />
              </div>

              <div
                style={{
                  maxHeight: 400,
                  overflowY: 'auto',
                  display: 'flex',
                  flexDirection: 'column',
                  gap: 6,
                }}
              >
                {displayedEvents.map((ev) => (
                  <div
                    key={`${ev.seq}-${ev.created_at}`}
                    style={{
                      background: 'var(--bg-inset)',
                      border: '1px solid var(--border-subtle)',
                      borderRadius: 'var(--radius-sm)',
                      padding: '8px 10px',
                      display: 'flex',
                      flexDirection: 'column',
                      gap: 4,
                    }}
                  >
                    <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                      <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                        <span className="badge badge-slate mono">#{ev.seq}</span>
                        <span className="badge badge-cyan mono">{ev.entity_type}</span>
                        <span className="mono" style={{ fontSize: 12, color: 'var(--text-primary)', fontWeight: 600 }}>
                          {ev.event_type}
                        </span>
                        <span className="mono" style={{ fontSize: 11, color: 'var(--text-muted)' }}>
                          {ev.entity_id}
                        </span>
                      </div>
                      <span className="mono" style={{ fontSize: 10.5, color: 'var(--text-muted)' }}>
                        {new Date(ev.created_at).toLocaleTimeString([], { hour12: false })}
                      </span>
                    </div>
                    {ev.payload && Object.keys(ev.payload).length > 0 && (
                      <div className="mono" style={{ fontSize: 11, color: 'var(--text-secondary)', wordBreak: 'break-word' }}>
                        {JSON.stringify(ev.payload)}
                      </div>
                    )}
                  </div>
                ))}
                {displayedEvents.length === 0 && (
                  <div style={{ color: 'var(--text-muted)', textAlign: 'center', padding: 20 }}>
                    No matching audit events.
                  </div>
                )}
              </div>
            </div>
          </div>
        </div>
      </div>
    </>
  );
};
