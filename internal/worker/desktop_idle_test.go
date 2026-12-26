// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestDesktopIdleProviders(t *testing.T) {
	for _, tc := range []struct {
		name           string
		wayland        bool
		x, dbus, login string
		want           int
	}{
		{"X11", false, "123456\n", "", "", 123},
		{"recent activity", false, "0", "", "", 0},
		{"Wayland prefers Mutter", true, "99999", "method return\n   uint64 5678\n", "", 5},
		{"fallback", false, "bad", "uint64 87000", "", 87},
		{"logind", false, "", "invalid", "IdleSinceHint=100000000\nIdleHint=yes", 200},
		{"logind active", false, "", "", "IdleHint=no\nIdleSinceHint=100000000", 0},
		{"no hints", false, "", "", "IdleHint=no\nIdleSinceHint=0", IdleUnsupported},
		{"unavailable", true, "", "", "", IdleUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("unbounded desktop query")
				}
				if name == "loginctl" && args[1] != "c1" {
					t.Fatalf("wrong desktop session: %v", args)
				}
				out := map[string]string{"xprintidle": tc.x, "dbus-send": tc.dbus, "loginctl": tc.login}[name]
				if out == "" {
					return nil, errors.New("unavailable")
				}
				return []byte(out), nil
			}
			if got := desktopIdleSeconds(t.Context(), run, true, tc.wayland, "c1", time.Unix(300, 0)); got != tc.want {
				t.Fatalf("idle=%d, want %d", got, tc.want)
			}
		})
	}
}

func TestUnsupportedIdleStillHonorsOwnerLimits(t *testing.T) {
	// Explicit idle_only MUST fail safe (pause/yield) when desktop idle cannot be measured.
	p := NewLocalPolicyEngine(OwnerPolicyConfig{LocalOverrideMode: "idle_only", PauseOnBattery: true})
	snap := PolicySnapshot{ProbedOK: true, ActiveTasks: 1, IdleSeconds: IdleUnsupported}
	if d := p.Evaluate(snap); d.CanAcceptTasks || !d.YieldActiveTask || d.Status != protocol.WorkerIdlePaused || !strings.Contains(d.Reason, "unavailable") {
		t.Fatalf("missing idle provider in idle_only must pause fail-safe: %+v", d)
	}
	snap.IdleSeconds = 0
	if d := p.Evaluate(snap); d.CanAcceptTasks || !d.YieldActiveTask {
		t.Fatalf("recent activity: %+v", d)
	}
	// Normal scheduled mode (not idle_only) still runs when idle telemetry is unsupported,
	// while still honoring battery and schedule constraints.
	sched := NewLocalPolicyEngine(OwnerPolicyConfig{LocalOverrideMode: "none", PauseOnBattery: true})
	snap.IdleSeconds = IdleUnsupported
	if d := sched.Evaluate(snap); !d.CanAcceptTasks || d.YieldActiveTask {
		t.Fatalf("scheduled mode should accept with unsupported idle: %+v", d)
	}
	snap.OnBattery = true
	if d := sched.Evaluate(snap); d.CanAcceptTasks || !d.YieldActiveTask {
		t.Fatalf("battery: %+v", d)
	}
	snap.OnBattery = false
	sched.ApplyManagerPolicy(protocol.WorkerPolicy{ScheduleGrid: protocol.ScheduleGrid{"mon": make([]bool, 48)}})
	if d := sched.Evaluate(snap); d.CanAcceptTasks || !d.YieldActiveTask {
		t.Fatalf("schedule: %+v", d)
	}
}
