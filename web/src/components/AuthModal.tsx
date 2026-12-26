// SPDX-License-Identifier: Apache-2.0
import React, { useState } from 'react';
import {
  getStoredBaseUrl,
  getStoredToken,
  setStoredBaseUrl,
  setStoredToken,
} from '../lib/api';

interface AuthModalProps {
  open: boolean;
  onClose: () => void;
  onSaved: () => void;
}

export const AuthModal: React.FC<AuthModalProps> = ({ open, onClose, onSaved }) => {
  const [baseUrl, setBaseUrl] = useState<string>(() => getStoredBaseUrl());
  const [token, setToken] = useState<string>(() => getStoredToken());

  if (!open) {
    return null;
  }

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    setStoredBaseUrl(baseUrl);
    setStoredToken(token);
    onSaved();
    onClose();
  };

  return (
    <div className="overlay-backdrop centered" onClick={onClose}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="panel-header">
          <h3 className="panel-title">Manager Connection &amp; Bearer Token</h3>
          <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>
            Close
          </button>
        </div>
        <form onSubmit={handleSubmit}>
          <div className="panel-body" style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
            <label className="field-label">
              Manager API Base URL (leave empty for same-origin embedded binary)
              <input
                type="text"
                className="input mono"
                value={baseUrl}
                onChange={(e) => setBaseUrl(e.target.value)}
                placeholder="https://localhost:8443"
              />
            </label>
            <label className="field-label">
              Bearer Token (rf_adm_ / rf_cli_) — stored locally in browser localStorage
              <input
                type="password"
                className="input mono"
                value={token}
                onChange={(e) => setToken(e.target.value)}
                placeholder="rf_adm_..."
                autoComplete="off"
              />
            </label>
            <div style={{ fontSize: 11.5, color: 'var(--text-muted)' }}>
              When RayFlock Monitor is served by the single-binary Manager via{' '}
              <span className="mono">go:embed</span>, leave Base URL blank so REST and WebSocket
              requests target the current host directly.
            </div>
          </div>
          <div className="drawer-footer">
            <button
              type="button"
              className="btn"
              onClick={() => {
                setBaseUrl('');
                setToken('');
              }}
            >
              Clear
            </button>
            <button type="submit" className="btn btn-primary">
              Save &amp; Reconnect
            </button>
          </div>
        </form>
      </div>
    </div>
  );
};
