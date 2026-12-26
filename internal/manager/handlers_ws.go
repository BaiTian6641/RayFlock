// SPDX-License-Identifier: Apache-2.0
package manager

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const (
	wsWriteTimeout      = 10 * time.Second
	workerPushQueueSize = 64
)

// handleWorkerWS handles `WS /api/v1/ws/worker`.
// Workers authenticate with a worker bearer token (`rf_wrk_...`), exchange
// WorkerClientMsg JSON envelopes (hello, heartbeat, task_progress, task_complete,
// task_failed, session_event, pong), stream 36-byte RFVF binary frames for active
// warm sessions, and receive WorkerServerMsg commands pushed from Scheduler & SessionCoordinator.
func (s *Server) handleWorkerWS(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r, false, "worker:connect", protocol.RoleWorker, protocol.RoleAdmin)
	if !ok {
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	s.wsWG.Add(1)
	defer s.wsWG.Done()
	conn.SetReadLimit(int64(protocol.RFVFHeaderSize + protocol.MaxFramePayloadBytes))

	connCtx, cancelConn := context.WithCancel(r.Context())
	wc := &workerConn{
		push:   make(chan protocol.WorkerServerMsg, workerPushQueueSize),
		cancel: cancelConn,
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-connCtx.Done():
				return
			case msg := <-wc.push:
				raw, merr := marshalWorkerMessage(msg)
				if merr != nil {
					continue
				}
				wctx, wcancel := context.WithTimeout(connCtx, wsWriteTimeout)
				werr := conn.Write(wctx, websocket.MessageText, raw)
				wcancel()
				if werr != nil {
					cancelConn()
					return
				}
			}
		}
	}()

	var workerID string
	defer func() {
		cancelConn()
		<-writerDone
		if workerID != "" && s.unregisterWorkerConn(workerID, wc.connGen) {
			s.recordAuditEvent(context.Background(), "worker", workerID, "worker_disconnected", map[string]any{})
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	for {
		msgType, data, err := conn.Read(connCtx)
		if err != nil || connCtx.Err() != nil {
			return
		}

		switch msgType {
		case websocket.MessageBinary:
			sid := wc.getActiveSession()
			if s.workerOwnsSession(connCtx, workerID, sid) {
				if owned, ok := s.sessions.(workerFrameSender); ok {
					owned.HandleWorkerFrameFrom(workerID, sid, data)
				} else {
					s.sessions.HandleWorkerFrame(sid, data)
				}
			}

		case websocket.MessageText:
			var msg protocol.WorkerClientMsg
			if err := json.Unmarshal(data, &msg); err != nil {
				s.logger.Debug("malformed worker ws json", "worker_id", workerID, "error", err)
				continue
			}

			switch msg.Type {
			case "hello":
				wid := principal.SubjectID
				if principal.Role == protocol.RoleAdmin && msg.Capabilities != nil && strings.TrimSpace(msg.Capabilities.WorkerID) != "" {
					wid = strings.TrimSpace(msg.Capabilities.WorkerID)
				}
				if wid == "" || workerID != "" {
					continue
				}
				workerID = wid
				wc.workerID = wid
				rec := s.buildWorkerRecordFromHello(connCtx, wid, msg.Capabilities, msg.Heartbeat)
				if msg.Heartbeat != nil && s.workerOwnsSession(connCtx, wid, rec.ActiveSessionID) {
					wc.acknowledgeSession(rec.ActiveSessionID)
				} else {
					rec.ActiveSessionID = ""
				}
				// Persist worker record first so REST self-policy calls triggered by hello_ack
				// always find the registered worker; registerWorkerConn then atomically
				// snapshots/enqueues hello_ack and registers wc under adminKeysMu -> workerMu.
				if err := s.store.UpsertWorker(connCtx, rec); err != nil {
					s.logger.Warn("upsert worker on hello failed", "worker_id", wid, "error", err)
				}
				s.registerWorkerConn(connCtx, rec, wc)
				s.recordAuditEvent(connCtx, "worker", wid, "worker_connected", map[string]any{
					"hostname": rec.Hostname,
					"os":       rec.OS,
					"arch":     rec.Arch,
					"status":   rec.Status,
				})

			case "session_event":
				if msg.SessionEvent == nil {
					continue
				}
				ev := *msg.SessionEvent
				if !s.handleWorkerSessionEvent(connCtx, wc, ev) {
					continue
				}
				s.events.Publish(protocol.AuditEvent{
					EntityType: "session",
					EntityID:   ev.SessionID,
					EventType:  "session_" + ev.Type,
					Payload:    mustJSON(ev),
					CreatedAt:  s.now(),
				})

			case "heartbeat":
				if workerID == "" {
					continue
				}
				if msg.Heartbeat != nil {
					sid := msg.Heartbeat.ActiveSessionID
					if sid != "" && !s.workerOwnsSession(connCtx, workerID, sid) {
						continue
					}
					if !wc.acknowledgeSession(sid) {
						continue
					}
				}
				if err := s.scheduler.OnWorkerMessage(connCtx, workerID, msg); err != nil && !errors.Is(err, protocol.ErrStaleLease) {
					s.logger.Debug("worker heartbeat handling error", "worker_id", workerID, "error", err)
				}

			case "task_progress", "task_complete", "task_failed":
				if workerID == "" {
					continue
				}
				if err := s.scheduler.OnWorkerMessage(connCtx, workerID, msg); err != nil {
					s.logger.Debug("worker task message rejected", "worker_id", workerID, "type", msg.Type, "task_id", msg.TaskID, "error", err)
				}

			case "pong":
				// Keepalive acknowledged.
			}
		}
	}
}

func marshalWorkerMessage(msg protocol.WorkerServerMsg) ([]byte, error) {
	if msg.Type == "hello_ack" {
		// Override omitempty: revoking/expiring the last signer must explicitly send [].
		expiries := msg.AdminKeyExpiries
		if expiries == nil {
			expiries = []int64{}
		}
		return json.Marshal(struct {
			protocol.WorkerServerMsg
			Keys     [][]byte `json:"admin_public_keys"`
			Expiries []int64  `json:"admin_key_expiries"`
		}{msg, msg.AdminPublicKeys, expiries})
	}
	return json.Marshal(msg)
}

func (s *Server) handleWorkerSessionEvent(ctx context.Context, wc *workerConn, ev protocol.SessionEvent) bool {
	if wc.workerID == "" || ev.SessionID == "" {
		return false
	}
	sess, err := s.store.GetSession(ctx, ev.SessionID)
	if err != nil || sess.AssignedWorkerID != wc.workerID || (ev.Epoch != 0 && ev.Epoch != sess.Epoch) {
		return false
	}
	// The Manager can persist CLOSED/EXPIRED before the worker drains its
	// output. Only the assigned worker's close can release that barrier.
	ended := sess.State == protocol.SessionClosed || sess.State == protocol.SessionExpired
	if ended && ev.Type != "closed" {
		return false
	}
	terminal := ev.Type == "closed" || (ev.Type == "error" && (ev.State == protocol.SessionClosed || ev.State == protocol.SessionExpired))
	if ev.Type == "ready" {
		ev.Type, ev.State = "state_changed", protocol.SessionWarm
	}
	ready := (ev.Type == "state_changed" && ev.State == protocol.SessionWarm) || ev.Type == "resync_done"
	if ready {
		// Do not tell subscribers B is warm while A is still draining.
		// Recheck after the coordinator call, which can race another push.
		wc.mu.RLock()
		allowed := wc.canActivate(ev.SessionID)
		wc.mu.RUnlock()
		if !allowed {
			return false
		}
		if ev.Epoch == 0 && sess.Epoch == 1 {
			ev.Epoch = sess.Epoch
		}
	}
	if h, ok := s.sessions.(workerSessionEventHandler); ok {
		err = h.HandleWorkerEvent(ctx, wc.workerID, ev)
		if err != nil && !terminal {
			s.logger.Debug("worker session_event rejected", "worker_id", wc.workerID, "session_id", ev.SessionID, "type", ev.Type, "error", err)
			return false
		}
	}
	if terminal {
		// A fatal error stops routing, but only "closed" acknowledges a
		// previously requested drain. Patch errors are recoverable.
		wc.endSession(ev.SessionID, ev.Type == "closed")
		if ev.Type == "closed" {
			if sig, ok := s.scheduler.(interface{ Signal() }); ok {
				sig.Signal()
			}
		}
		// Older coordinators reject "closed" or only notify on error. Finish
		// the lease, subscriber streams and pins through the coordinator.
		if !ended && s.workerOwnsSession(ctx, wc.workerID, ev.SessionID) {
			if err := s.sessions.CloseSession(ctx, ev.SessionID, "worker "+ev.Type); err != nil {
				s.logger.Warn("close worker session", "session_id", ev.SessionID, "error", err)
			}
		}
	} else if ready {
		return wc.acknowledgeSession(ev.SessionID)
	}
	return true
}

func (s *Server) buildWorkerRecordFromHello(
	ctx context.Context,
	workerID string,
	caps *protocol.NodeCapabilities,
	hb *protocol.WorkerHeartbeat,
) protocol.WorkerRecord {
	now := s.now()
	var rec protocol.WorkerRecord
	if existing, err := s.store.GetWorker(ctx, workerID); err == nil {
		rec = existing
	} else {
		rec.WorkerID = workerID
		rec.CreatedAt = now
		rec.ScheduleGrid = protocol.ScheduleGrid{}
		rec.SharedMounts = map[string]string{}
		rec.ThroughputEMA = map[string]float64{}
		rec.LocalOverrideMode = "none"
		rec.UMAPressureLevel = "normal"
	}

	rec.WorkerID = workerID
	rec.UpdatedAt = now
	rec.LastHeartbeatAt = now

	if caps != nil {
		if caps.Hostname != "" {
			rec.Hostname = caps.Hostname
		}
		if caps.OS != "" {
			rec.OS = caps.OS
		}
		if caps.Arch != "" {
			rec.Arch = caps.Arch
		}
		if caps.SessionType != "" {
			rec.SessionType = caps.SessionType
		}
		rec.UnifiedMemory = caps.UnifiedMemory
		rec.AdmissionBudgetMB = caps.AdmissionBudgetMB
		rec.BlenderRuntimes = caps.BlenderRuntimes
		rec.GPUDevices = caps.GPUDevices
		rec.VerifiedCaps = caps.Verified
	}
	if rec.Hostname == "" {
		rec.Hostname = workerID
	}

	if hb != nil {
		if hb.Status != "" {
			rec.Status = hb.Status
		}
		if hb.GPUDevices != nil {
			rec.GPUDevices = hb.GPUDevices
		}
		if hb.AdmissionBudgetMB > 0 {
			rec.AdmissionBudgetMB = hb.AdmissionBudgetMB
		}
		if hb.UMAPressureLevel != "" {
			rec.UMAPressureLevel = hb.UMAPressureLevel
		}
		if hb.LocalOverrideMode != "" {
			rec.LocalOverrideMode = hb.LocalOverrideMode
		}
		rec.ActiveTasks = hb.ActiveTasks
		rec.ActiveSessionID = hb.ActiveSessionID
		// Always keep Manager's authoritative server clock (`now`) for LastHeartbeatAt;
		// never trust remote worker wall clocks (prevents NTP skew offline sweeps and future-timestamp spoofing).
	}
	if rec.Status == "" {
		rec.Status = protocol.WorkerDetected
	}
	return rec
}

// handleEventsWS handles `WS /api/v1/ws/events` for live RayFlock Monitor updates.
// Supports Bearer auth via `Authorization` header or `?token=` query parameter.
func (s *Server) handleEventsWS(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, true, "events:read", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	s.wsWG.Add(1)
	defer s.wsWG.Done()

	connCtx, cancelConn := context.WithCancel(r.Context())
	ch, unsub := s.events.Subscribe(connCtx)
	defer func() {
		unsub()
		cancelConn()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	// Drain client messages / detect client disconnect cleanly.
	go func() {
		defer cancelConn()
		for {
			if _, _, rerr := conn.Read(connCtx); rerr != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-connCtx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			raw, merr := json.Marshal(ev)
			if merr != nil {
				continue
			}
			wctx, wcancel := context.WithTimeout(connCtx, wsWriteTimeout)
			werr := conn.Write(wctx, websocket.MessageText, raw)
			wcancel()
			if werr != nil {
				return
			}
		}
	}
}

// handleSessionWS handles `WS /api/v1/ws/sessions/{id}`.
// Receives declarative SessionDiff JSON text frames, routes them to SessionCoordinator,
// and streams back 36-byte RFVF binary frames (WS BinaryMessage) plus SessionEvent JSON
// control messages (WS TextMessage).
func (s *Server) handleSessionWS(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, true, "sessions:write", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}

	sessionID := strings.TrimSpace(r.PathValue("id"))
	if sessionID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "session id is required")
		return
	}

	connCtx, cancelConn := context.WithCancel(r.Context())
	framesCh, ctrlCh, unsub, err := s.sessions.SubscribeFrames(connCtx, sessionID)
	if err != nil {
		cancelConn()
		s.writeDomainError(w, err)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		unsub()
		cancelConn()
		return
	}
	s.wsWG.Add(1)
	defer s.wsWG.Done()
	conn.SetReadLimit(4 << 20)

	errEvents := make(chan protocol.SessionEvent, 8)
	writerDone := make(chan struct{})

	go func() {
		defer close(writerDone)
		// Renew even while Read is blocked on an idle viewport.
		ticker := time.NewTicker(max(time.Millisecond, s.cfg.SessionLeaseTTL/3))
		defer ticker.Stop()
		fCh := framesCh
		cCh := ctrlCh
		for {
			if fCh == nil && cCh == nil {
				cancelConn()
				return
			}
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				if _, err := s.sessions.RenewLease(connCtx, sessionID); err != nil {
					cancelConn()
					return
				}
			case rawFrame, ok := <-fCh:
				if !ok {
					fCh = nil
					continue
				}
				wctx, wcancel := context.WithTimeout(connCtx, wsWriteTimeout)
				werr := conn.Write(wctx, websocket.MessageBinary, rawFrame)
				wcancel()
				if werr != nil {
					cancelConn()
					return
				}
			case ev, ok := <-cCh:
				if !ok {
					cCh = nil
					continue
				}
				raw, merr := json.Marshal(ev)
				if merr != nil {
					continue
				}
				wctx, wcancel := context.WithTimeout(connCtx, wsWriteTimeout)
				werr := conn.Write(wctx, websocket.MessageText, raw)
				wcancel()
				if werr != nil {
					cancelConn()
					return
				}
			case ev := <-errEvents:
				raw, merr := json.Marshal(ev)
				if merr != nil {
					continue
				}
				wctx, wcancel := context.WithTimeout(connCtx, wsWriteTimeout)
				werr := conn.Write(wctx, websocket.MessageText, raw)
				wcancel()
				if werr != nil {
					cancelConn()
					return
				}
			}
		}
	}()

	defer func() {
		unsub()
		cancelConn()
		<-writerDone
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	if _, err := s.sessions.RenewLease(connCtx, sessionID); err != nil {
		return
	}

	for {
		msgType, data, err := conn.Read(connCtx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText {
			continue
		}

		var msg struct {
			Type string `json:"type"`
			protocol.SessionDiff
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			sendSessionError(errEvents, protocol.SessionEvent{
				SessionID: sessionID,
				Type:      "error",
				Message:   "invalid SessionDiff JSON: " + err.Error(),
				Timestamp: s.now(),
			})
			continue
		}

		if msg.Type == "keepalive" || msg.Type == "ping" {
			if _, err := s.sessions.RenewLease(connCtx, sessionID); err != nil {
				return
			}
			continue
		}
		diff := msg.SessionDiff
		if diff.SessionID == "" {
			diff.SessionID = sessionID
		}
		if diff.Class == "" {
			diff.Class = protocol.DiffHot
		}

		var applyErr error
		if diff.Class == protocol.DiffResync && diff.ManifestHash != "" {
			applyErr = s.sessions.ResyncSnapshot(connCtx, sessionID, diff.ManifestHash, diff.Epoch)
		} else {
			applyErr = s.sessions.ApplyDiff(connCtx, sessionID, diff)
		}
		if applyErr != nil {
			sendSessionError(errEvents, protocol.SessionEvent{
				SessionID: sessionID,
				Type:      "error",
				Epoch:     diff.Epoch,
				Rev:       diff.Rev,
				Message:   applyErr.Error(),
				Timestamp: s.now(),
			})
		}
	}
}

func sendSessionError(ch chan<- protocol.SessionEvent, ev protocol.SessionEvent) {
	select {
	case ch <- ev:
	default:
	}
}

func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("{}")
	}
	return raw
}
