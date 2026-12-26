// SPDX-License-Identifier: Apache-2.0
//go:build windows

package wintray

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	wmDestroy       = 0x0002
	wmClose         = 0x0010
	wmCommand       = 0x0111
	wmNull          = 0x0000
	wmAppTray       = 0x8001
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205
	wmContextMenu   = 0x007B

	nimAdd    = 0x00000000
	nimModify = 0x00000001
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004
	nifInfo    = 0x00000010

	niifInfo = 0x00000001

	mfString    = 0x00000000
	mfGrayed    = 0x00000001
	mfChecked   = 0x00000008
	mfSeparator = 0x00000800

	tpmRightButton = 0x0002
	tpmBottomAlign = 0x0020

	cfUnicodeText = 13
	gmemMoveable  = 0x0002

	hkeyCurrentUser = 0x80000001
	keyRead         = 0x20019
	keySetValue     = 0x0002
	regSZ           = 1

	createNoWindow = 0x08000000
	idiApplication = 32512
)

var (
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modShell32  = syscall.NewLazyDLL("shell32.dll")
	modAdvapi32 = syscall.NewLazyDLL("advapi32.dll")

	procGetModuleHandleW     = modKernel32.NewProc("GetModuleHandleW")
	procGlobalAlloc          = modKernel32.NewProc("GlobalAlloc")
	procGlobalLock           = modKernel32.NewProc("GlobalLock")
	procGlobalUnlock         = modKernel32.NewProc("GlobalUnlock")
	procRegisterClassExW     = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW      = modUser32.NewProc("CreateWindowExW")
	procDefWindowProcW       = modUser32.NewProc("DefWindowProcW")
	procGetMessageW          = modUser32.NewProc("GetMessageW")
	procTranslateMessage     = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW     = modUser32.NewProc("DispatchMessageW")
	procPostQuitMessage      = modUser32.NewProc("PostQuitMessage")
	procPostMessageW         = modUser32.NewProc("PostMessageW")
	procDestroyWindow        = modUser32.NewProc("DestroyWindow")
	procCreatePopupMenu      = modUser32.NewProc("CreatePopupMenu")
	procAppendMenuW          = modUser32.NewProc("AppendMenuW")
	procTrackPopupMenu       = modUser32.NewProc("TrackPopupMenu")
	procDestroyMenu          = modUser32.NewProc("DestroyMenu")
	procGetCursorPos         = modUser32.NewProc("GetCursorPos")
	procSetForegroundWindow  = modUser32.NewProc("SetForegroundWindow")
	procLoadIconW            = modUser32.NewProc("LoadIconW")
	procMessageBoxW          = modUser32.NewProc("MessageBoxW")
	procOpenClipboard        = modUser32.NewProc("OpenClipboard")
	procEmptyClipboard       = modUser32.NewProc("EmptyClipboard")
	procSetClipboardData     = modUser32.NewProc("SetClipboardData")
	procCloseClipboard       = modUser32.NewProc("CloseClipboard")
	procShellNotifyIconW     = modShell32.NewProc("Shell_NotifyIconW")
	procRegCreateKeyExW      = modAdvapi32.NewProc("RegCreateKeyExW")
	procRegOpenKeyExW        = modAdvapi32.NewProc("RegOpenKeyExW")
	procRegQueryValueExW     = modAdvapi32.NewProc("RegQueryValueExW")
	procRegSetValueExW       = modAdvapi32.NewProc("RegSetValueExW")
	procRegDeleteValueW      = modAdvapi32.NewProc("RegDeleteValueW")
	procRegCloseKey          = modAdvapi32.NewProc("RegCloseKey")
)

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type point struct {
	x, y int32
}

type msg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
}

type notifyIconDataW struct {
	cbSize           uint32
	hwnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     uintptr
}

// TrayHost runs a native Win32 Notification Area tray icon without any console window.
type TrayHost struct {
	mu            sync.Mutex
	hwnd          uintptr
	hIcon         uintptr
	tooltip       string
	menuProvider  func() []MenuItem
	onAction      func(MenuAction)
	onDoubleClick func()
}

var (
	activeHostMu sync.Mutex
	activeHost   *TrayHost
)

// NewTrayHost constructs a Win32 system tray controller.
func NewTrayHost(tooltip string, menuProvider func() []MenuItem, onAction func(MenuAction), onDoubleClick func()) *TrayHost {
	return &TrayHost{
		tooltip:       tooltip,
		menuProvider:  menuProvider,
		onAction:      onAction,
		onDoubleClick: onDoubleClick,
	}
}

// Run starts the Win32 message pump on the locked OS thread until Quit is invoked.
func (h *TrayHost) Run() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	activeHostMu.Lock()
	activeHost = h
	activeHostMu.Unlock()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	hIcon, _, _ := procLoadIconW.Call(0, idiApplication)
	h.hIcon = hIcon

	className, _ := syscall.UTF16PtrFromString("RayFlockTrayWindowClass")
	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		lpfnWndProc:   syscall.NewCallback(trayWndProc),
		hInstance:     hInst,
		hIcon:         hIcon,
		lpszClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, err := procCreateWindowExW.Call(
		0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(className)),
		0, 0, 0, 0, 0, 0, 0, hInst, 0,
	)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowExW failed: %w", err)
	}
	h.mu.Lock()
	h.hwnd = hwnd
	h.mu.Unlock()

	h.shellNotify(nimAdd, nifMessage|nifIcon|nifTip, h.tooltip, "", "")
	defer h.shellNotify(nimDelete, 0, "", "", "")

	var m msg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}

// SetTooltip updates the tray icon hover tooltip text.
func (h *TrayHost) SetTooltip(tip string) {
	h.mu.Lock()
	h.tooltip = tip
	hwnd := h.hwnd
	h.mu.Unlock()
	if hwnd != 0 {
		h.shellNotify(nimModify, nifTip, tip, "", "")
	}
}

// ShowNotification displays a native Windows balloon/toast notification from the tray icon.
func (h *TrayHost) ShowNotification(title, body string) {
	h.mu.Lock()
	hwnd := h.hwnd
	tip := h.tooltip
	h.mu.Unlock()
	if hwnd != 0 {
		h.shellNotify(nimModify, nifInfo|nifTip, tip, title, body)
	}
}

// Quit stops the Win32 tray message loop cleanly on its owning thread.
func (h *TrayHost) Quit() {
	h.mu.Lock()
	hwnd := h.hwnd
	h.mu.Unlock()
	if hwnd != 0 {
		procPostMessageW.Call(hwnd, wmClose, 0, 0)
	}
}

func (h *TrayHost) shellNotify(cmd, flags uint32, tip, infoTitle, infoBody string) {
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hwnd = h.hwnd
	nid.uID = 1
	nid.uFlags = flags
	nid.uCallbackMessage = wmAppTray
	nid.hIcon = h.hIcon
	copyUTF16(nid.szTip[:], tip)
	if flags&nifInfo != 0 {
		copyUTF16(nid.szInfoTitle[:], infoTitle)
		copyUTF16(nid.szInfo[:], infoBody)
		nid.dwInfoFlags = niifInfo
	}
	procShellNotifyIconW.Call(uintptr(cmd), uintptr(unsafe.Pointer(&nid)))
}

func (h *TrayHost) showContextMenu() {
	if h.menuProvider == nil {
		return
	}
	items := h.menuProvider()
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	for _, it := range items {
		if it.Separator {
			procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
			continue
		}
		var flags uintptr = mfString
		if !it.Enabled {
			flags |= mfGrayed
		}
		if it.Checked {
			flags |= mfChecked
		}
		labelPtr, _ := syscall.UTF16PtrFromString(it.Label)
		procAppendMenuW.Call(hMenu, flags, uintptr(it.ID), uintptr(unsafe.Pointer(labelPtr)))
	}
	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(h.hwnd)
	procTrackPopupMenu.Call(hMenu, tpmBottomAlign|tpmRightButton, uintptr(pt.x), uintptr(pt.y), 0, h.hwnd, 0)
	procPostMessageW.Call(h.hwnd, wmNull, 0, 0)
}

func trayWndProc(hwnd uintptr, uMsg uint32, wParam, lParam uintptr) uintptr {
	activeHostMu.Lock()
	h := activeHost
	activeHostMu.Unlock()

	switch uMsg {
	case wmAppTray:
		switch uint32(lParam) {
		case wmRButtonUp, wmContextMenu:
			if h != nil {
				h.showContextMenu()
			}
			return 0
		case wmLButtonDblClk:
			if h != nil && h.onDoubleClick != nil {
				go h.onDoubleClick()
			}
			return 0
		}
	case wmCommand:
		if h != nil && h.onAction != nil {
			id := MenuAction(wParam & 0xFFFF)
			go h.onAction(id)
		}
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(uMsg), wParam, lParam)
	return ret
}

func copyUTF16(dst []uint16, s string) {
	u, err := syscall.UTF16FromString(s)
	if err != nil {
		return
	}
	if len(u) > len(dst) {
		u = u[:len(dst)]
		u[len(u)-1] = 0
	}
	copy(dst, u)
}

// CopyToClipboard copies UTF-16 text into the Windows clipboard.
func CopyToClipboard(text string) error {
	utf16, err := syscall.UTF16FromString(text)
	if err != nil {
		return err
	}
	byteLen := uintptr(len(utf16) * 2)
	var owner uintptr
	activeHostMu.Lock()
	if activeHost != nil {
		activeHost.mu.Lock()
		owner = activeHost.hwnd
		activeHost.mu.Unlock()
	}
	activeHostMu.Unlock()
	r, _, _ := procOpenClipboard.Call(owner)
	if r == 0 {
		return fmt.Errorf("OpenClipboard failed")
	}
	defer procCloseClipboard.Call()
	procEmptyClipboard.Call()
	hMem, _, _ := procGlobalAlloc.Call(gmemMoveable, byteLen)
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc failed")
	}
	ptr, _, _ := procGlobalLock.Call(hMem)
	if ptr == 0 {
		return fmt.Errorf("GlobalLock failed")
	}
	dst := unsafe.Slice((*uint16)(unsafe.Pointer(ptr)), len(utf16))
	copy(dst, utf16)
	procGlobalUnlock.Call(hMem)
	if res, _, _ := procSetClipboardData.Call(cfUnicodeText, hMem); res == 0 {
		return fmt.Errorf("SetClipboardData failed")
	}
	return nil
}

// ShowMessageBox displays a native Windows modal dialog.
func ShowMessageBox(title, body string) {
	t, _ := syscall.UTF16PtrFromString(title)
	b, _ := syscall.UTF16PtrFromString(body)
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(b)), uintptr(unsafe.Pointer(t)), 0x40)
}

// OpenWebAppWindow opens url in a chromeless Microsoft Edge app window (with browser fallback).
func OpenWebAppWindow(rawURL string) {
	edgeCandidates := []string{
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "Microsoft", "Edge", "Application", "msedge.exe"),
	}
	for _, edge := range edgeCandidates {
		if info, err := os.Stat(edge); err == nil && !info.IsDir() {
			cmd := exec.Command(edge, "--app="+rawURL)
			cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
			if err := cmd.Start(); err == nil {
				return
			}
		}
	}
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
	_ = cmd.Start()
}

// HideChildConsole configures a child exec.Cmd to run without flashing a Windows console window.
func HideChildConsole(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
}

const runKeyPath = `Software\Microsoft\Windows\CurrentVersion\Run`

// IsAutoStartEnabled checks whether HKCU\...\Run contains an entry for appName.
func IsAutoStartEnabled(appName string) bool {
	sub, _ := syscall.UTF16PtrFromString(runKeyPath)
	var hKey uintptr
	ret, _, _ := procRegOpenKeyExW.Call(hkeyCurrentUser, uintptr(unsafe.Pointer(sub)), 0, keyRead, uintptr(unsafe.Pointer(&hKey)))
	if ret != 0 {
		return false
	}
	defer procRegCloseKey.Call(hKey)
	val, _ := syscall.UTF16PtrFromString(appName)
	ret, _, _ = procRegQueryValueExW.Call(hKey, uintptr(unsafe.Pointer(val)), 0, 0, 0, 0)
	return ret == 0
}

// SetAutoStart toggles a user-session login entry in HKCU\...\Run (never Session 0).
func SetAutoStart(appName, commandLine string, enable bool) error {
	sub, _ := syscall.UTF16PtrFromString(runKeyPath)
	var hKey uintptr
	ret, _, _ := procRegCreateKeyExW.Call(
		hkeyCurrentUser, uintptr(unsafe.Pointer(sub)), 0, 0, 0, keySetValue, 0,
		uintptr(unsafe.Pointer(&hKey)), 0,
	)
	if ret != 0 {
		return fmt.Errorf("RegCreateKeyExW failed: %d", ret)
	}
	defer procRegCloseKey.Call(hKey)
	val, _ := syscall.UTF16PtrFromString(appName)
	if !enable {
		procRegDeleteValueW.Call(hKey, uintptr(unsafe.Pointer(val)))
		return nil
	}
	data, _ := syscall.UTF16FromString(strings.TrimSpace(commandLine))
	ret, _, _ = procRegSetValueExW.Call(
		hKey, uintptr(unsafe.Pointer(val)), 0, regSZ,
		uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)*2),
	)
	if ret != 0 {
		return fmt.Errorf("RegSetValueExW failed: %d", ret)
	}
	return nil
}
