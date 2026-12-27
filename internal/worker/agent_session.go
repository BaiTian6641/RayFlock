// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// Older Managers sent codec on the envelope or embedded start settings.
func sessionCodec(data, raw []byte) string {
	if len(raw) == 0 {
		type settings struct {
			Codec json.RawMessage `json:"codec"`
		}
		var msg struct{ Session, Diff settings }
		if json.Unmarshal(data, &msg) != nil {
			return ""
		}
		raw = msg.Diff.Codec
		if len(raw) == 0 {
			raw = msg.Session.Codec
		}
	}
	var name string
	if len(raw) == 0 || json.Unmarshal(raw, &name) == nil {
		return name
	}
	switch string(raw) {
	case "1":
		return "WEBP_SDR8"
	case "2":
		return "RGBA8_RAW"
	case "3":
		return "RGBA16F_ZSTD"
	case "4":
		return "PNG_SDR8"
	default:
		return "unsupported"
	}
}

// One session goroutine owns the handle and its sandbox. The WS reader
// registers provisioning synchronously and appends commands under agent.mu.
type activeWarmSession struct {
	session         protocol.WarmSession
	cancel          context.CancelCauseFunc
	pending         []sessionCommand
	wake            chan struct{}
	done            chan struct{}
	ready, stopping bool
	resyncing       bool
	closeMessage    string
	width, height   int
	codec           string
	latestRev       uint64
}

type sessionCommand struct {
	diff       *protocol.SessionDiff
	epoch, rev uint64
}

func (s *activeWarmSession) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (a *WorkerAgent) startWarmSession(parent context.Context, msg protocol.WorkerServerMsg) {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	resync := msg.Type == "session_resync"
	ctx, cancel := context.WithCancelCause(parent)
	s := &activeWarmSession{session: *msg.Session, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{}), latestRev: msg.Session.LatestRev,
		width: 640, height: 360, codec: a.cfg.WarmCodec}
	var job protocol.Job
	if msg.Job != nil {
		job = *msg.Job
	}
	a.mu.Lock()
	var drainingTasks []<-chan struct{}
	if !resync && len(a.activeTasks) > 0 {
		for _, rt := range a.activeTasks {
			if !rt.stopping.Load() {
				a.mu.Unlock()
				cancel(nil)
				a.sendSessionEvent(parent, s.session.SessionID, "closed", protocol.SessionClosed, s.session.Epoch, s.session.LatestRev, "worker busy with batch task")
				return
			}
			if rt.done != nil {
				drainingTasks = append(drainingTasks, rt.done)
			}
		}
	}
	prev := a.activeSession
	if prev != nil {
		if prev.session.SessionID == s.session.SessionID {
			s.width, s.height, s.codec = prev.width, prev.height, prev.codec
			// A resync retains the same Manager reservation across epochs.
			prev.resyncing = resync
		}
		prev.stopping = true
		prev.cancel(nil)
	}
	a.mu.Unlock()
	for _, ch := range drainingTasks {
		select {
		case <-ch:
		case <-parent.Done():
			cancel(nil)
			return
		}
	}
	if prev != nil {
		// Neither frame format carries a session ID. Join the pump, handle and terminal
		// event write before even advertising the next session in a heartbeat.
		<-prev.done
	}
	if job.Spec.ResolutionX > 0 {
		s.width = job.Spec.ResolutionX
	}
	if job.Spec.ResolutionY > 0 {
		s.height = job.Spec.ResolutionY
	}
	if d := msg.Diff; d != nil {
		if d.ResolutionX != nil {
			s.width = *d.ResolutionX
		}
		if d.ResolutionY != nil {
			s.height = *d.ResolutionY
		}
	}
	switch job.Spec.OutputFormat {
	case "WEBP":
		s.codec = "WEBP_SDR8"
	case "PNG":
		s.codec = "PNG_SDR8"
	}
	if codec := job.Spec.Tags["codec"]; codec != "" {
		s.codec = codec
	}
	if msg.SessionCodec != "" {
		s.codec = msg.SessionCodec
	}
	var valid bool
	s.codec, valid = protocol.NormalizeFrameCodecName(s.codec)
	a.mu.Lock()
	a.activeSession = s
	a.mu.Unlock()
	a.execWG.Go(func() {
		defer close(s.done)
		defer cancel(nil)
		sess := s.session
		defer func() {
			a.mu.Lock()
			s.stopping = true
			skip, rev := s.resyncing, s.latestRev
			a.mu.Unlock()
			if !skip && parent.Err() == nil {
				a.sendSessionEvent(parent, sess.SessionID, "closed", protocol.SessionClosed, sess.Epoch, rev, s.closeMessage)
			}
			a.mu.Lock()
			if a.activeSession == s {
				a.activeSession = nil
			}
			a.mu.Unlock()
		}()
		if ctx.Err() != nil {
			return
		}
		if !valid {
			s.closeMessage = "unsupported RFVF codec"
			return
		}
		if _, decision := a.buildHeartbeat(ctx); !decision.CanAcceptTasks {
			s.closeMessage = decision.Reason
			return
		}
		if resync {
			a.sendSessionEvent(parent, sess.SessionID, "resync_started", protocol.SessionResyncing, sess.Epoch, sess.LatestRev, "")
		}
		if err := a.serveWarmSession(ctx, parent, s, job, resync); err != nil {
			s.closeMessage = err.Error()
		}
	})
}

func (a *WorkerAgent) serveWarmSession(ctx, parent context.Context, s *activeWarmSession, job protocol.Job, resync bool) error {
	sess := s.session
	if sess.ManifestHash != "" {
		if job.ManifestHash != "" && job.ManifestHash != sess.ManifestHash {
			return errors.New("session and job manifest hashes differ")
		}
		job.ManifestHash = sess.ManifestHash
	}
	dir, err := os.MkdirTemp(filepath.Join(a.cacheDir, "sandboxes"), "session_"+sanitizeFileToken(sess.SessionID)+"_*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	blend, env, err := a.prepareScene(ctx, &job, dir)
	if err != nil {
		return err
	}
	caps := a.currentCapabilities(a.policy.Config())
	if sess.Engine == protocol.EngineEEVEE && !caps.Verified.EEVEEVerified {
		return errors.New("EEVEE GPU disabled or unavailable")
	}
	backend := primaryBackend(caps)
	ctx = a.withSceneOptions(ctx, env, job)
	handle, err := a.cfg.Executor.StartWarmSession(ctx, protocol.WarmSessionStartSpec{
		Session: sess, SandboxDir: dir, BlendPath: blend, BlenderBinary: selectBlenderBinary(caps, sess.BlenderVersion),
		DeviceBackend: backend, GPUUUIDs: selectedUUIDs(caps, backend), ResolutionX: s.width, ResolutionY: s.height,
		Codec: s.codec, AllowAutoexec: a.autoexecAllowed(job),
	})
	if err != nil {
		return err
	}
	if handle == nil {
		return errors.New("warm session failed to start")
	}
	closeHandle := sync.OnceValue(handle.Close)
	defer func() { _ = closeHandle() }()
	a.mu.Lock()
	s.ready = true
	stopped := s.stopping || a.activeSession != s
	a.mu.Unlock()
	if stopped || ctx.Err() != nil {
		return nil
	}
	kind := "state_changed"
	if resync {
		kind = "resync_done"
	}
	a.sendSessionEvent(parent, sess.SessionID, kind, protocol.SessionWarm, sess.Epoch, sess.LatestRev, "warm session ready")

	var events <-chan protocol.SessionEvent
	if h, ok := handle.(interface {
		Events() <-chan protocol.SessionEvent
	}); ok {
		events = h.Events()
	}
	// Keep reading stdout while the command pipe is busy, including when
	// Python reports many errors for an early batch of queued edits.
	writerCtx, stopWriter := context.WithCancel(ctx)
	var writerErr error
	writerDone := make(chan struct{})
	a.execWG.Go(func() {
		defer close(writerDone)
		writerErr = a.writeSessionCommands(writerCtx, s, handle)
	})
	defer func() {
		stopWriter()
		_ = closeHandle()
		<-writerDone
	}()
	writerResult := writerDone
	frames := handle.Frames()
	for frames != nil || events != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-writerResult:
			writerResult = nil
			if writerErr != nil {
				return writerErr
			}
			if err := closeHandle(); err != nil {
				return err
			}
			if events == nil {
				return nil
			}
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if ev.Epoch == 0 {
				ev.Epoch = sess.Epoch
			}
			switch ev.Type {
			case "ack_rev":
				ev.State = protocol.SessionRendering
			case "closed":
				// Publish once, after both the writer and the frame reader exit.
				s.closeMessage = ev.Message
				a.mu.Lock()
				stopping := s.stopping
				a.mu.Unlock()
				if !stopping && ev.Message == "" {
					return errors.New("warm session exited unexpectedly")
				}
				return nil
			case "error":
			default:
				continue
			}
			a.sendSessionEvent(parent, sess.SessionID, ev.Type, ev.State, ev.Epoch, ev.Rev, ev.Message)
		case frame, ok := <-frames:
			if !ok {
				frames = nil
				continue
			}
			// Canceling a WebSocket write can tear down the shared connection.
			// Let an in-flight write finish before acknowledging replacement.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := a.sendBinary(parent, frame); err != nil {
				return err
			}
		}
	}
	return errors.New("warm session exited unexpectedly")
}

func (a *WorkerAgent) writeSessionCommands(ctx context.Context, s *activeWarmSession, h contracts.WarmSessionHandle) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.wake:
		}
		a.mu.Lock()
		batch, stop := s.pending, s.stopping
		s.pending = nil
		a.mu.Unlock()
		if stop {
			return nil
		}
		for _, cmd := range batch {
			var err error
			if cmd.diff != nil {
				err = h.SendDiff(ctx, *cmd.diff)
			} else {
				err = h.CancelRevision(ctx, cmd.epoch, cmd.rev)
			}
			if err != nil {
				return err
			}
		}
	}
}

func (a *WorkerAgent) forwardSessionDiff(diff protocol.SessionDiff) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.activeSession
	if s == nil || s.stopping || diff.SessionID != s.session.SessionID || diff.Epoch != s.session.Epoch {
		return
	}
	// Track the cancel fence separately. Successive tiles share a revision.
	s.latestRev = max(s.latestRev, diff.Rev)
	s.pending = append(s.pending, sessionCommand{diff: &diff})
	s.notify()
}

func (a *WorkerAgent) cancelSessionRevision(msg protocol.WorkerServerMsg) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.activeSession
	if s == nil || s.stopping {
		return false
	}
	id := msg.CancelTaskID
	epoch, rev := s.session.Epoch, s.latestRev
	if msg.Session != nil {
		if id == "" {
			id = msg.Session.SessionID
		}
		epoch, rev = msg.Session.Epoch, msg.Session.LatestRev
	}
	if d := msg.Diff; d != nil {
		if id == "" {
			id = d.SessionID
		}
		epoch, rev = d.Epoch, d.Rev
	}
	if id != s.session.SessionID && (id != "" || msg.Type != "session_cancel") {
		return false
	}
	if epoch == 0 {
		epoch = s.session.Epoch
	}
	if rev == 0 {
		rev = s.latestRev
	}
	s.pending = append(s.pending, sessionCommand{epoch: epoch, rev: rev})
	s.notify()
	return true
}

func (a *WorkerAgent) stopWarmSession(target *protocol.WarmSession) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.activeSession
	if s == nil || (target != nil && target.SessionID != s.session.SessionID) {
		return
	}
	s.stopping = true
	if !s.ready {
		s.cancel(nil)
	}
	s.notify()
}
