// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// StartWarmSession launches blender/live_session/warm_session_worker.py with a
// length-prefixed 36-byte RFVF binary frame reader and NDJSON stdin command pipe.
func (e *SubprocessBlenderExecutor) StartWarmSession(
	ctx context.Context,
	spec protocol.WarmSessionStartSpec,
) (contracts.WarmSessionHandle, error) {
	if err := requireBlendFile(spec.BlendPath); err != nil {
		return nil, err
	}
	opts := launchOptionsFrom(ctx)
	blenderBin := e.resolveBlenderBinary(spec.BlenderBinary)
	if blenderBin == "" {
		return nil, &TaskExecError{Class: protocol.ErrClassFatal, Detail: "blender executable not found"}
	}

	sessionDir := spec.SandboxDir
	if sessionDir == "" {
		var err error
		sessionDir, err = os.MkdirTemp("", "rayflock-warm-*")
		if err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return nil, err
	}

	specPath := filepath.Join(sessionDir, "warm_session_spec.json")
	wire := struct {
		protocol.WarmSessionStartSpec
		Codec string `json:"codec,omitempty"`
	}{spec, opts.Codec}
	specBytes, err := json.MarshalIndent(wire, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(specPath, specBytes, 0o600); err != nil {
		return nil, err
	}

	scriptPath := filepath.Join(e.cfg.ScriptsDir, "live_session", "warm_session_worker.py")
	scriptArgs := []string{"--spec", specPath}

	var frameLn net.Listener
	if !e.cfg.WarmFrameStdout {
		var lerr error
		frameLn, lerr = net.Listen("tcp", "127.0.0.1:0")
		if lerr != nil {
			return nil, fmt.Errorf("listen warm frame socket: %w", lerr)
		}
		scriptArgs = append(scriptArgs, "--frame-addr", frameLn.Addr().String())
	} else {
		scriptArgs = append(scriptArgs, "--frame-mode", "stdout")
	}

	args := BuildBlenderArgs(spec.BlendPath, scriptPath, spec.AllowAutoexec, scriptArgs)
	cmd := exec.Command(blenderBin, args...)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		if frameLn != nil {
			_ = frameLn.Close()
		}
		return nil, err
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		if frameLn != nil {
			_ = frameLn.Close()
		}
		return nil, err
	}
	stderr := &tailBuffer{limit: MaxStderrCaptureBytes}
	cmd.Stderr = stderr
	extraEnv := map[string]string{}
	maps.Copy(extraEnv, opts.EnvOverrides)
	if strings.EqualFold(spec.DeviceBackend, "OPTIX") {
		if cacheDir, cerr := e.telemetry.EnsureOptiXCacheDir(); cerr == nil {
			extraEnv["OPTIX_CACHE_PATH"] = cacheDir
		}
	}

	sp, err := StartSupervisedCommand(ctx, cmd, ProcessSupervisionOpts{
		GraceTimeout:   e.cfg.GraceTimeout,
		DisableEcoQoS:  true,
		PreventSleep:   true,
		ScrubPythonEnv: true,
		ExtraEnv:       extraEnv,
	})
	if err != nil {
		if frameLn != nil {
			_ = frameLn.Close()
		}
		return nil, err
	}

	h := &subprocessWarmSessionHandle{
		proc: sp, stdin: stdinPipe, graceTimeout: e.cfg.GraceTimeout,
		events: make(chan protocol.SessionEvent, 64), frames: make(chan []byte, 4),
		closing: make(chan struct{}), done: make(chan struct{}),
	}
	go h.run(ctx, stdoutPipe, frameLn)
	timer := time.NewTimer(e.cfg.WarmReadyTimeout)
	defer timer.Stop()
	select {
	case ev, ok := <-h.events:
		if ok && ev.Type == "ready" && ctx.Err() == nil {
			return h, nil
		}
		err = fmt.Errorf("warm Blender session exited before ready: %s %s", ev.Message, stderr.String())
	case <-timer.C:
		err = errors.New("timed out waiting for Blender ready")
	case <-ctx.Done():
		err = ctx.Err()
	}
	_ = sp.KillNow()
	_ = h.Close()
	return nil, err
}

type subprocessWarmSessionHandle struct {
	proc          *SupervisedProcess
	stdin         io.WriteCloser
	graceTimeout  time.Duration
	stdinMu       sync.Mutex
	closeOnce     sync.Once
	closing, done chan struct{}
	frames        chan []byte
	events        chan protocol.SessionEvent
}

func (h *subprocessWarmSessionHandle) Events() <-chan protocol.SessionEvent { return h.events }
func (h *subprocessWarmSessionHandle) Frames() <-chan []byte                { return h.frames }

func (h *subprocessWarmSessionHandle) SendDiff(ctx context.Context, diff protocol.SessionDiff) error {
	return h.writeControl(ctx, map[string]any{"cmd": "apply_diff", "diff": diff})
}

func (h *subprocessWarmSessionHandle) CancelRevision(ctx context.Context, epoch, rev uint64) error {
	return h.writeControl(ctx, map[string]any{"cmd": "cancel", "epoch": epoch, "rev": rev})
}

func (h *subprocessWarmSessionHandle) writeControl(ctx context.Context, msg any) error {
	h.stdinMu.Lock()
	defer h.stdinMu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.closing:
		return errors.New("warm session closing")
	case <-h.done:
		return errors.New("warm session exited")
	default:
		return json.NewEncoder(h.stdin).Encode(msg)
	}
}

func (h *subprocessWarmSessionHandle) Close() error {
	h.closeOnce.Do(func() {
		close(h.closing)
		// Bound shutdown even if Blender has stopped reading its command pipe.
		timer := time.AfterFunc(h.graceTimeout, func() { _ = h.proc.KillNow() })
		defer timer.Stop()
		h.stdinMu.Lock()
		_, _ = io.WriteString(h.stdin, "{\"cmd\":\"shutdown\"}\n")
		_ = h.stdin.Close()
		h.stdinMu.Unlock()
		<-h.done
	})
	return nil
}

// The stdout reader owns process reaping. In particular, a startup failure
// before Python connects the frame socket must also unblock Accept.
func (h *subprocessWarmSessionHandle) run(ctx context.Context, stdout io.ReadCloser, ln net.Listener) {
	defer close(h.done)
	defer close(h.frames)
	defer close(h.events)
	frameCtx, cancelFrame := context.WithCancel(ctx)
	defer cancelFrame()
	var wg sync.WaitGroup
	if ln != nil {
		wg.Go(func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			stop := context.AfterFunc(frameCtx, func() { _ = conn.Close() })
			defer stop()
			br := bufio.NewReaderSize(conn, 64*1024)
			for {
				frame, err := ReadLengthPrefixedRFVF(br)
				if err != nil {
					return
				}
				h.publishFrame(frame)
			}
		})
	}
	br := bufio.NewReaderSize(stdout, 64*1024)
	for {
		// In stdout mode the four-byte prefix of a <=64MiB frame
		// always starts with 0..4. Blender's text log is interleaved.
		first, err := br.Peek(1)
		if err != nil {
			break
		}
		if ln == nil && first[0] <= 4 {
			frame, err := ReadLengthPrefixedRFVF(br)
			if err != nil {
				_ = h.proc.KillNow()
				break
			}
			h.publishFrame(frame)
			continue
		}
		line, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			continue
		}
		var ev protocol.SessionEvent
		if json.Unmarshal(line, &ev) == nil {
			switch ev.Type {
			case "ready", "ack_rev", "error", "closed", "canceled":
				select {
				case h.events <- ev:
				default:
					select {
					case h.events <- ev:
					case <-h.closing:
					case <-ctx.Done():
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	_ = h.proc.Wait()
	cancelFrame()
	if ln != nil {
		_ = ln.Close()
	}
	wg.Wait()
}

func (h *subprocessWarmSessionHandle) publishFrame(frame []byte) {
	select {
	case h.frames <- frame:
	default:
		select {
		case <-h.frames:
		default:
		}
		h.frames <- frame
	}
}
