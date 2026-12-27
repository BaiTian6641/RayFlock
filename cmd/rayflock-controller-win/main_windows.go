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

const controllerRegName = "RayFlockController"

type controllerApp struct {
	mu           sync.Mutex
	exePath      string
	rayflockBin  string
	dataDir      string
	scriptsDir   string
	extZip       string
	child        *exec.Cmd
	health       wintray.HealthSummary
	tray         *wintray.TrayHost
}

func main() {
	exe, _ := os.Executable()
	cfgDir, _ := os.UserConfigDir()
	dataDir := filepath.Join(cfgDir, "rayflock", "manager")
	_ = os.MkdirAll(dataDir, 0o700)

	app := &controllerApp{
		exePath:     exe,
		rayflockBin: wintray.DetectSiblingBinary(exe, "rayflock.exe", "rayflock_windows_amd64.exe"),
		dataDir:     dataDir,
		scriptsDir:  filepath.Join(filepath.Dir(exe), "blender"),
		extZip:      filepath.Join(filepath.Dir(exe), "rayflock_blender_extension.zip"),
	}

	app.tray = wintray.NewTrayHost(
		"RayFlock Controller",
		app.buildMenu,
		app.handleAction,
		func() { wintray.OpenWebAppWindow("https://127.0.0.1:8443") },
	)

	go app.superviseManager()
	go app.pollLoop()
	_ = app.tray.Run()
	app.stopChild()
}

func (a *controllerApp) certPath() string {
	return filepath.Join(a.dataDir, "tls", "server.crt")
}

func (a *controllerApp) adminTokenPath() string {
	return filepath.Join(filepath.Dir(a.dataDir), "admin.token")
}

func (a *controllerApp) logPath() string {
	return filepath.Join(a.dataDir, "controller.log")
}

func (a *controllerApp) readAdminToken() string {
	if b, err := os.ReadFile(a.adminTokenPath()); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t
		}
	}
	if b, err := os.ReadFile(a.logPath()); err == nil {
		if t := wintray.ExtractAdminTokenFromLog(string(b)); t != "" {
			_ = os.WriteFile(a.adminTokenPath(), []byte(t+"\n"), 0o600)
			return t
		}
	}
	return ""
}

func (a *controllerApp) superviseManager() {
	a.startChild()
	time.Sleep(1800 * time.Millisecond)
	a.readAdminToken()
	wintray.OpenWebAppWindow("https://127.0.0.1:8443")
}

func (a *controllerApp) startChild() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.child != nil && a.child.Process != nil {
		return
	}
	args := []string{
		"up",
		"--listen", ":8443",
		"--data-dir", a.dataDir,
		"--idle-only=false",
		"--tray-listen", "127.0.0.1:8445",
		"--companion-listen", "127.0.0.1:8446",
	}
	if _, err := os.Stat(filepath.Join(a.scriptsDir, "runtime", "probe_node.py")); err == nil {
		args = append(args, "--blender-scripts-dir", a.scriptsDir)
	}
	if blenders := wintray.DetectWindowsBlenderPaths(os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")); len(blenders) > 0 {
		args = append(args, "--blender", blenders[0])
	}
	cmd := exec.Command(a.rayflockBin, args...)
	wintray.HideChildConsole(cmd)
	if logFile, err := os.OpenFile(a.logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err != nil {
		a.tray.ShowNotification("RayFlock Controller", "Failed to start rayflock.exe: "+err.Error())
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

func (a *controllerApp) stopChild() {
	a.mu.Lock()
	c := a.child
	a.child = nil
	a.mu.Unlock()
	if c != nil && c.Process != nil {
		_ = c.Process.Kill()
	}
}

func (a *controllerApp) pollLoop() {
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		h := wintray.QueryManagerHealth(context.Background(), a.certPath())
		a.mu.Lock()
		a.health = h
		a.mu.Unlock()
		if h.Online {
			a.readAdminToken()
			a.tray.SetTooltip(fmt.Sprintf("RayFlock Controller (%d/%d Ready)", h.WorkersReady, h.WorkersTotal))
		} else {
			a.tray.SetTooltip("RayFlock Controller (Starting...)")
		}
	}
}

func (a *controllerApp) buildMenu() []wintray.MenuItem {
	a.mu.Lock()
	h := a.health
	a.mu.Unlock()
	status := "RayFlock Controller · Starting..."
	if h.Online {
		status = fmt.Sprintf("RayFlock Controller · %d/%d Ready", h.WorkersReady, h.WorkersTotal)
	}
	return []wintray.MenuItem{
		{Label: status, Enabled: false},
		{Separator: true},
		{ID: wintray.ActionOpenMonitor, Label: "Open Cluster Monitor", Enabled: true},
		{ID: wintray.ActionOpenTray, Label: "Open Local Worker Control", Enabled: true},
		{Separator: true},
		{ID: wintray.ActionCopyPIN, Label: "Copy 6-Digit Pairing PIN", Enabled: h.Online},
		{ID: wintray.ActionInstallBlender, Label: "Install Blender Extension", Enabled: true},
		{Separator: true},
		{ID: wintray.ActionToggleAutoStart, Label: "Start with Windows (User Session)", Enabled: true, Checked: wintray.IsAutoStartEnabled(controllerRegName)},
		{ID: wintray.ActionRestart, Label: "Restart Controller", Enabled: true},
		{Separator: true},
		{ID: wintray.ActionExit, Label: "Exit RayFlock Controller", Enabled: true},
	}
}

func (a *controllerApp) handleAction(act wintray.MenuAction) {
	switch act {
	case wintray.ActionOpenMonitor:
		wintray.OpenWebAppWindow("https://127.0.0.1:8443")
	case wintray.ActionOpenTray:
		wintray.OpenWebAppWindow(wintray.TrayDashboardURL(a.dataDir))
	case wintray.ActionCopyPIN:
		a.mintAndCopyPIN()
	case wintray.ActionInstallBlender:
		a.installBlenderExtension()
	case wintray.ActionToggleAutoStart:
		enabled := !wintray.IsAutoStartEnabled(controllerRegName)
		if err := wintray.SetAutoStart(controllerRegName, `"`+a.exePath+`"`, enabled); err != nil {
			wintray.ShowMessageBox("RayFlock Controller", "Failed to update startup setting: "+err.Error())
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

func (a *controllerApp) mintAndCopyPIN() {
	tok := a.readAdminToken()
	fp := wintray.ReadCertFingerprintSHA256(a.certPath())
	if tok == "" || fp == "" {
		wintray.ShowMessageBox("RayFlock Controller", "Manager admin token or TLS certificate is not ready yet.")
		return
	}
	cmd := exec.Command(a.rayflockBin, "token", "pin", "--manager", "https://127.0.0.1:8443", "--tls-fp", fp, "--token", tok)
	wintray.HideChildConsole(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		wintray.ShowMessageBox("RayFlock Controller", "Failed to mint PIN:\n"+string(out))
		return
	}
	pin := wintray.ParsePairingPIN(string(out))
	if pin != "" {
		_ = wintray.CopyToClipboard(pin)
		a.tray.ShowNotification("RayFlock Pairing PIN: "+pin, "Copied to clipboard (valid 10m).\nTLS FP: "+fp[:16]+"...")
	}
}

func (a *controllerApp) installBlenderExtension() {
	if _, err := os.Stat(a.extZip); err != nil {
		wintray.ShowMessageBox("RayFlock Controller", "Place rayflock_blender_extension.zip next to "+filepath.Base(a.exePath))
		return
	}
	blenders := wintray.DetectWindowsBlenderPaths(os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"))
	if len(blenders) == 0 {
		wintray.ShowMessageBox("RayFlock Controller", "No Blender installation found under Program Files\\Blender Foundation.")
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
