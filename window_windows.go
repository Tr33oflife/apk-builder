//go:build windows

package main

// The native window shell (v0.9.11): the app opens its OWN
// Windows window — title bar, minimize/maximize, the X — with
// the existing web UI inside it on WebView2 (the Edge engine,
// present on Windows 10/11). Since v0.9.20 the X sends the
// app to the system tray by default (a Settings toggle
// restores X-quits): the window is subclassed so its close
// hides instead of destroying, and the watchers, the queue
// and any running build keep going with no window open.
// Quitting — from the tray menu or /api/quit — runs the same
// shutdown as ever (cancel the running build so its process
// tree is not orphaned, then exit), so nothing the program
// opened is left running behind it.

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	webview2 "github.com/jchv/go-webview2"
)

// runAppWindow shows the shell window at url and blocks until
// it closes, then runs onClosed. It returns false when the
// WebView2 runtime is unavailable, so the caller can fall back
// to the default browser exactly as before.
func runAppWindow(url string, onClosed func()) bool {
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:     false,
		AutoFocus: true,
		DataPath:  filepath.Join(DataDir(), "WebView2"),
		WindowOptions: webview2.WindowOptions{
			Title:  "APK Builder",
			Width:  1240,
			Height: 880,
			Center: true,
		},
	})
	if w == nil {
		return false
	}
	defer w.Destroy()
	w.Navigate(url)
	// Close-to-tray (v0.9.20): register the window with the
	// tray and subclass it, so its X can hide instead of
	// destroy. If subclassing fails, nothing is registered
	// and the window behaves exactly as before (X quits).
	hwnd := uintptr(w.Window())
	if hwnd != 0 {
		if old, _, _ := procSetWindowLongPtrW.Call(hwnd, gwlpWndProc, webViewSubclassProc); old != 0 {
			origWebViewProc = old
		}
		appWindow.Lock()
		appWindow.hwnd = hwnd
		appWindow.wv = w
		appWindow.quitting = false
		appWindow.Unlock()
	}
	w.Run()
	appWindow.Lock()
	appWindow.hwnd = 0
	appWindow.wv = nil
	appWindow.Unlock()
	if onClosed != nil {
		onClosed()
	}
	return true
}

var (
	procSetWindowLongPtrW = user32DLL.NewProc("SetWindowLongPtrW")
	procCallWindowProcW   = user32DLL.NewProc("CallWindowProcW")
)

// gwlpWndProc is GWLP_WNDPROC (-4) in unsigned form.
const gwlpWndProc = ^uintptr(3)

const wmCloseMsg = 0x0010

// appWindow tracks the shell window so the tray icon can
// reopen or quit the app while it lives in the tray.
var appWindow struct {
	sync.Mutex
	hwnd     uintptr
	wv       webview2.WebView
	quitting bool
}

var origWebViewProc uintptr
var firstTrayHide atomic.Bool

var webViewSubclassProc = syscall.NewCallback(webViewWindowProc)

// webViewWindowProc subclasses the webview window: a close
// that should go to the tray is swallowed after hiding the
// window; everything else chains to the library's own proc.
func webViewWindowProc(hwnd uintptr, msg uint32, wparam, lparam uintptr) uintptr {
	if msg == wmCloseMsg && closeToTrayFn != nil && closeToTrayFn() && !appWindowIsQuitting() {
		procShowWindow.Call(hwnd, 0) // SW_HIDE
		if firstTrayHide.CompareAndSwap(false, true) {
			platformNotify("APK Builder is still running", "It's in the system tray — watchers and builds keep going. Double-click the tray icon to reopen it; right-click it to quit.")
		}
		return 0
	}
	r, _, _ := procCallWindowProcW.Call(origWebViewProc, hwnd, uintptr(msg), wparam, lparam)
	return r
}

func appWindowIsQuitting() bool {
	appWindow.Lock()
	defer appWindow.Unlock()
	return appWindow.quitting
}

// showAppWindow restores the shell window from the tray (or
// the taskbar) and brings it to the front. It is also what a
// second launch effectively does through
// focusExistingWindow — FindWindow finds a hidden window.
func showAppWindow() {
	appWindow.Lock()
	hwnd := appWindow.hwnd
	appWindow.Unlock()
	if hwnd == 0 {
		return
	}
	procShowWindow.Call(hwnd, 9) // SW_RESTORE
	procSetForegroundWin.Call(hwnd)
}

// quitAppWindow is the tray's Quit: with a window shell it
// ends the webview loop so main runs the normal shutdown;
// without one (browser fallback) it asks main's shutdown
// directly.
func quitAppWindow() {
	appWindow.Lock()
	appWindow.quitting = true
	wv := appWindow.wv
	appWindow.Unlock()
	if wv != nil {
		wv.Terminate()
		return
	}
	if quitRequestFn != nil {
		quitRequestFn()
	}
}

var (
	user32DLL            = syscall.NewLazyDLL("user32.dll")
	procFindWindowW      = user32DLL.NewProc("FindWindowW")
	procShowWindow       = user32DLL.NewProc("ShowWindow")
	procSetForegroundWin = user32DLL.NewProc("SetForegroundWindow")
	procMessageBoxW      = user32DLL.NewProc("MessageBoxW")
)

// focusExistingWindow brings the already-running copy's window
// to the front (second-launch hand-off) and reports whether it
// found one.
func focusExistingWindow() bool {
	title, err := syscall.UTF16PtrFromString("APK Builder")
	if err != nil {
		return false
	}
	hwnd, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(title)))
	if hwnd == 0 {
		return false
	}
	procShowWindow.Call(hwnd, 9) // SW_RESTORE
	procSetForegroundWin.Call(hwnd)
	return true
}

// fatalDialog shows a startup failure the GUI way — a
// windowsgui process has no console for the stderr line.
func fatalDialog(msg string) {
	title, _ := syscall.UTF16PtrFromString("APK Builder")
	body, _ := syscall.UTF16PtrFromString(msg)
	procMessageBoxW.Call(0,
		uintptr(unsafe.Pointer(body)),
		uintptr(unsafe.Pointer(title)),
		0x10) // MB_ICONERROR
}
