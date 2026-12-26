// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// Bound each Linux desktop query so a stalled provider cannot hold the policy
// loop past the owner-yield target. XWayland may miss native Wayland activity.
func desktopIdleSeconds(ctx context.Context, run CommandRunner, x11, wayland bool, session string, now time.Time) int {
	query := func(name string, args ...string) string {
		probe, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		out, err := run(probe, name, args...)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	xIdle := func() int {
		if x11 {
			if ms, err := strconv.ParseUint(query("xprintidle"), 10, 64); err == nil {
				return int(ms / 1000)
			}
		}
		return IdleUnsupported
	}
	if !wayland {
		if idle := xIdle(); idle != IdleUnsupported {
			return idle
		}
	}
	reply := query("dbus-send", "--session", "--print-reply", "--dest=org.gnome.Mutter.IdleMonitor",
		"/org/gnome/Mutter/IdleMonitor/Core", "org.gnome.Mutter.IdleMonitor.GetIdletime")
	if fields := strings.Fields(reply); len(fields) >= 2 && fields[len(fields)-2] == "uint64" {
		if ms, err := strconv.ParseUint(fields[len(fields)-1], 10, 64); err == nil {
			return int(ms / 1000)
		}
	}
	if wayland {
		if idle := xIdle(); idle != IdleUnsupported {
			return idle
		}
	}
	if session == "" {
		session = "self"
	}
	reply = query("loginctl", "show-session", session, "--property=IdleHint", "--property=IdleSinceHint")
	// logind reports the last change to IdleHint in realtime microseconds.
	// A zero timestamp means the desktop has never supplied an idle hint.
	var since int64
	var active bool
	for line := range strings.SplitSeq(reply, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "IdleHint":
			active = value == "no" || value == "false"
		case "IdleSinceHint":
			since, _ = strconv.ParseInt(value, 10, 64)
		}
	}
	if since <= 0 || since > now.UnixMicro() {
		return IdleUnsupported
	}
	if active {
		return 0
	}
	return int((now.UnixMicro() - since) / 1_000_000)
}
