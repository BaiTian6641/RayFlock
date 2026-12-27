// SPDX-License-Identifier: Apache-2.0
//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/wintray"
)

const workerRegName = "RayFlockWorker"

type workerApp struct {
	mu          sync.Mutex
	exePath     string
	rayflockBin string
	dataDir     string
	tokenFile   string
	scriptsDir  string
	extZip      string
	child       *exec.Cmd
	state       wintray.WorkerStateSummary
	tray        *wintray.TrayHost
	pairURL     string
	stopPair    func()
}

func main() {
	exe, _ := os.Executable()
	cfgDir, _ := os.UserConfigDir()
	dataDir := filepath.Join(cfgDir, "rayflock", "worker")
	_ = os.MkdirAll(dataDir, 0o700)

	app := &workerApp{
		exePath:     exe,
		rayflockBin: wintray.DetectSiblingBinary(exe, "rayflock.exe", "rayflock_windows_amd64.exe"),
		dataDir:     dataDir,
		tokenFile:   filepath.Join(dataDir, "worker.token"),
		scriptsDir:  filepath.Join(filepath.Dir(exe), "blender"),
		extZip:      filepath.Join(filepath.Dir(exe), "rayflock_blender_extension.zip"),
	}

	app.tray = wintray.NewTrayHost(
		"RayFlock Worker",
		app.buildMenu,
		app.handleAction,
		func() {
			if app.isEnrolled() {
				wintray.OpenWebAppWindow(wintray.TrayDashboardURL(app.dataDir))
			} else {
				app.openPairingWizard()
			}
		},
	)

	go app.bootstrap()
	go app.pollLoop()
	_ = app.tray.Run()
	if app.stopPair != nil {
		app.stopPair()
	}
	app.stopChild()
}

func (a *workerApp) isEnrolled() bool {
	info, err := os.Stat(a.tokenFile)
	return err == nil && info.Size() > 0
}

func (a *workerApp) bootstrap() {
	if a.isEnrolled() {
		a.startChild()
	} else {
		a.openPairingWizard()
	}
}

func (a *workerApp) openPairingWizard() {
	a.mu.Lock()
	if a.pairURL == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "win-worker"
		}
		url, stop, err := wintray.StartPairingWizardServer("wrk-"+strings.ToLower(host), a.handlePairSubmit)
		if err == nil {
			a.pairURL = url
			a.stopPair = stop
		}
	}
	u := a.pairURL
	a.mu.Unlock()
	if u != "" {
		wintray.OpenWebAppWindow(u)
	}
}

func (a *workerApp) handlePairSubmit(_ context.Context, req wintray.PairRequest) error {
	args := []string{
		"worker", "join",
		"--manager", req.ManagerURL,
		"--pin", req.PIN,
		"--data-dir", a.dataDir,
		"--token-file", a.tokenFile,
	}
	if strings.TrimSpace(req.TLSFP) != "" {
		args = append(args, "--tls-fp", strings.TrimSpace(req.TLSFP))
	}
	if strings.TrimSpace(req.WorkerID) != "" {
		args = append(args, "--worker-id", strings.TrimSpace(req.WorkerID))
	}
	cmd := exec.Command(a.rayflockBin, args...)
	wintray.HideChildConsole(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	a.stopChild()
	a.startChild()
	a.mu.Lock()
	stopPair := a.stopPair
	a.pairURL = ""
	a.stopPair = nil
	a.mu.Unlock()
	if stopPair != nil {
		go func() {
			time.Sleep(500 * time.Millisecond)
			stopPair()
		}()
	}
	a.tray.ShowNotification("RayFlock Worker Paired", "Connected to "+req.ManagerURL)
	return nil
}

func (a *workerApp) startChild() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.child != nil && a.child.Process != nil {
		return
	}
	args := []string{
		"worker",
		"--data-dir", a.dataDir,
		"--token-file", a.tokenFile,
		"--tray-listen", "127.0.0.1:8445",
	}
	if _, err := os.Stat(filepath.Join(a.scriptsDir, "runtime", "probe_node.py")); err == nil {
		args = append(args, "--blender-scripts-dir", a.scriptsDir)
	}
	if blenders := wintray.DetectWindowsBlenderPaths(os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")); len(blenders) > 0 {
		args = append(args, "--blender", blenders[0])
	}
	cmd := exec.Command(a.rayflockBin, args...)
	wintray.HideChildConsole(cmd)
	if logFile, err := os.OpenFile(filepath.Join(a.dataDir, "worker.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err != nil {
		a.tray.ShowNotification("RayFlock Worker", "Failed to start rayflock.exe: "+err.Error())
		return
	}
	a.child = cmd
	go func(c *exec.Cmd) {
		_ = c.Wait()
		a.mu.Lock()
		if a.child == c {
			a.child = nil
		}
		a.mu.Unlock()
	}(cmd)
}

func (a *workerApp) stopChild() {
	a.mu.Lock()
	c := a.child
	a.child = nil
	a.mu.Unlock()
	if c != nil && c.Process != nil {
		_ = c.Process.Kill()
	}
}

func (a *workerApp) pollLoop() {
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if !a.isEnrolled() {
			a.tray.SetTooltip("RayFlock Worker (Not Paired)")
			continue
		}
		st := wintray.QueryWorkerTrayState(context.Background(), wintray.ReadTrayToken(a.dataDir))
		a.mu.Lock()
		a.state = st
		a.mu.Unlock()
		if st.Online {
			a.tray.SetTooltip(fmt.Sprintf("RayFlock Worker (%s · %s)", st.WorkerID, strings.ToUpper(st.Mode)))
		} else {
			a.tray.SetTooltip("RayFlock Worker (Starting...)")
		}
	}
}

func (a *workerApp) buildMenu() []wintray.MenuItem {
	a.mu.Lock()
	st := a.state
	a.mu.Unlock()
	status := "RayFlock Worker · Not Paired"
	if a.isEnrolled() {
		if st.Online {
			status = fmt.Sprintf("%s · %s", st.WorkerID, strings.ToUpper(st.Mode))
		} else {
			status = "RayFlock Worker · Starting..."
		}
	}
	return []wintray.MenuItem{
		{Label: status, Enabled: false},
		{Separator: true},
		{ID: wintray.ActionOpenTray, Label: "Open Worker Control Panel", Enabled: a.isEnrolled()},
		{ID: wintray.ActionOpenPair, Label: "Pair with Controller...", Enabled: true},
		{Separator: true},
		{ID: wintray.ActionModeActive, Label: "Mode: Active (Always Ready)", Enabled: st.Online, Checked: st.Mode == "active"},
		{ID: wintray.ActionModeIdleOnly, Label: "Mode: Idle-Only (Owner-First)", Enabled: st.Online, Checked: st.Mode == "idle_only"},
		{ID: wintray.ActionModeDrain, Label: "Mode: Drain", Enabled: st.Online, Checked: st.Mode == "drain"},
		{ID: wintray.ActionModePause, Label: "Mode: Pause", Enabled: st.Online, Checked: st.Mode == "paused"},
		{Separator: true},
		{ID: wintray.ActionInstallBlender, Label: "Install Blender Extension", Enabled: true},
		{ID: wintray.ActionToggleAutoStart, Label: "Start with Windows (User Session)", Enabled: true, Checked: wintray.IsAutoStartEnabled(workerRegName)},
		{ID: wintray.ActionRestart, Label: "Restart Worker", Enabled: a.isEnrolled()},
		{Separator: true},
		{ID: wintray.ActionExit, Label: "Exit RayFlock Worker", Enabled: true},
	}
}

func (a *workerApp) handleAction(act wintray.MenuAction) {
	ctx := context.Background()
	switch act {
	case wintray.ActionOpenTray:
		wintray.OpenWebAppWindow(wintray.TrayDashboardURL(a.dataDir))
	case wintray.ActionOpenPair:
		a.openPairingWizard()
	case wintray.ActionModeActive:
		_ = wintray.SetWorkerTrayMode(ctx, "active", wintray.ReadTrayToken(a.dataDir))
	case wintray.ActionModeIdleOnly:
		_ = wintray.SetWorkerTrayMode(ctx, "idle_only", wintray.ReadTrayToken(a.dataDir))
	case wintray.ActionModeDrain:
		_ = wintray.SetWorkerTrayMode(ctx, "drain", wintray.ReadTrayToken(a.dataDir))
	case wintray.ActionModePause:
		_ = wintray.SetWorkerTrayMode(ctx, "paused", wintray.ReadTrayToken(a.dataDir))
	case wintray.ActionInstallBlender:
		a.installBlenderExtension()
	case wintray.ActionToggleAutoStart:
		enabled := !wintray.IsAutoStartEnabled(workerRegName)
		if err := wintray.SetAutoStart(workerRegName, `"`+a.exePath+`"`, enabled); err != nil {
			wintray.ShowMessageBox("RayFlock Worker", "Failed to update startup setting: "+err.Error())
		}
	case wintray.ActionRestart:
		a.stopChild()
		time.Sleep(500 * time.Millisecond)
		a.startChild()
	case wintray.ActionExit:
		a.stopChild()
		a.tray.Quit()
	}
}

func (a *workerApp) installBlenderExtension() {
	if _, err := os.Stat(a.extZip); err != nil {
		wintray.ShowMessageBox("RayFlock Worker", "Place rayflock_blender_extension.zip next to "+filepath.Base(a.exePath))
		return
	}
	blenders := wintray.DetectWindowsBlenderPaths(os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"))
	if len(blenders) == 0 {
		wintray.ShowMessageBox("RayFlock Worker", "No Blender installation found under Program Files\\Blender Foundation.")
		return
	}
	cmd := exec.Command(blenders[0], "--command", "extension", "install-file", "-r", "user_default", "-e", a.extZip)
	wintray.HideChildConsole(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		wintray.ShowMessageBox("Blender Extension Install Failed", string(out))
		return
	}
	wintray.ShowMessageBox("RayFlock Blender Extension Installed", "Installed and enabled into:\n"+blenders[0])
}
