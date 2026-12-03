//go:build windows

package main

// Tray-balloon notifications (v0.9.18): the app is an
// unpackaged exe with no installer, so WinRT toasts — which
// demand a registered AppUserModelID and a Start Menu
// shortcut — are out of reach without extra machinery. The
// classic Shell_NotifyIcon balloon needs none of that: it
// pops in the notification area and lands in the Action
// Center, attributed to APK Builder via the tray icon's tip.
//
// A hidden message-only window owns the icon; its thread
// pumps messages for the icon's lifetime. Balloons are
// posted with NIM_MODIFY from whichever goroutine raised the
// event — Shell_NotifyIcon is safe to call across threads.

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

var (
	shell32        = syscall.NewLazyDLL("shell32.dll")
	user32         = syscall.NewLazyDLL("user32.dll")
	notifyKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	procRegisterClassExW = user32.NewProc("RegisterClassExW")
	procCreateWindowExW  = user32.NewProc("CreateWindowExW")
	procGetMessageW      = user32.NewProc("GetMessageW")
	procTranslateMessage = user32.NewProc("TranslateMessage")
	procDispatchMessageW = user32.NewProc("DispatchMessageW")
	procDefWindowProcW   = user32.NewProc("DefWindowProcW")
	procPostMessageW     = user32.NewProc("PostMessageW")
	procLoadIconW        = user32.NewProc("LoadIconW")
	procPostQuitMessage  = user32.NewProc("PostQuitMessage")
	procMessageBeep      = user32.NewProc("MessageBeep")
	procCreatePopupMenu  = user32.NewProc("CreatePopupMenu")
	procAppendMenuW      = user32.NewProc("AppendMenuW")
	procTrackPopupMenu   = user32.NewProc("TrackPopupMenu")
	procGetCursorPos     = user32.NewProc("GetCursorPos")
	procDestroyMenu      = user32.NewProc("DestroyMenu")
	procSetForegroundWnd = user32.NewProc("SetForegroundWindow")
	procGetModuleHandleW = notifyKernel32.NewProc("GetModuleHandleW")
)

const (
	nimAdd    = 0x00000000
	nimModify = 0x00000001
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004
	nifInfo    = 0x00000010

	// trayCallbackMsg is the icon's callback message
	// (WM_APP+3): its lparam carries the mouse message.
	trayCallbackMsg = 0x8003
	wmRButtonUp     = 0x0205
	wmLButtonDblClk = 0x0203

	mfString       = 0x0000
	tpmRightButton = 0x0002
	tpmReturnCmd   = 0x0100

	idTrayOpen = 1
	idTrayQuit = 2

	niifInfo = 0x00000001

	wmClose   = 0x0010
	wmDestroy = 0x0002

	idiApplication = 32512
)

// hwndMessageParent is (HWND)-3: a message-only window.
const hwndMessageParent = ^uintptr(2)

type notifyIconDataW struct {
	CbSize            uint32
	HWnd              uintptr
	UID               uint32
	UFlags            uint32
	UCallbackMessage  uint32
	HIcon             uintptr
	SzTip             [128]uint16
	DwState           uint32
	DwStateMask       uint32
	SzInfo            [256]uint16
	UTimeoutOrVersion uint32
	SzInfoTitle       [64]uint16
	DwInfoFlags       uint32
	GuidItem          [16]byte
	HBalloonIcon      uintptr
}

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type pointW struct {
	X int32
	Y int32
}

type msgW struct {
	HWnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      pointW
}

var trayState struct {
	sync.Mutex
	hwnd  uintptr
	hicon uintptr
	ready bool
}

func trayWndProc(hwnd uintptr, msg uint32, wparam, lparam uintptr) uintptr {
	if msg == trayCallbackMsg {
		// The tray icon was clicked (v0.9.20): a double-click
		// reopens the app window; a right-click offers the
		// Open / Quit menu.
		switch lparam {
		case wmLButtonDblClk:
			showAppWindow()
		case wmRButtonUp:
			showTrayMenu(hwnd)
		}
		return 0
	}
	if msg == wmDestroy {
		data := notifyIconDataW{HWnd: hwnd, UID: 1}
		data.CbSize = uint32(unsafe.Sizeof(data))
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&data)))
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wparam, lparam)
	return r
}

func platformNotifyStart() {
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		hinst, _, _ := procGetModuleHandleW.Call(0)
		className, err := syscall.UTF16PtrFromString("ApkBuilderNotifyWindow")
		if err != nil {
			return
		}
		wc := wndClassExW{
			LpfnWndProc:   syscall.NewCallback(trayWndProc),
			HInstance:     hinst,
			LpszClassName: className,
		}
		wc.CbSize = uint32(unsafe.Sizeof(wc))
		procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
		windowName, err := syscall.UTF16PtrFromString("APK Builder notifications")
		if err != nil {
			return
		}
		hwnd, _, _ := procCreateWindowExW.Call(0,
			uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(windowName)),
			0, 0, 0, 0, 0, hwndMessageParent, 0, hinst, 0)
		if hwnd == 0 {
			return
		}
		// The exe's own icon (resource 1, from the .syso the
		// build embeds); the stock application icon if absent.
		hicon, _, _ := procLoadIconW.Call(hinst, 1)
		if hicon == 0 {
			hicon, _, _ = procLoadIconW.Call(0, idiApplication)
		}
		data := notifyIconDataW{HWnd: hwnd, UID: 1, UFlags: nifIcon | nifTip | nifMessage, HIcon: hicon, UCallbackMessage: trayCallbackMsg}
		data.CbSize = uint32(unsafe.Sizeof(data))
		if tip, err := syscall.UTF16FromString("APK Builder"); err == nil {
			copy(data.SzTip[:], tip)
		}
		procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&data)))
		trayState.Lock()
		trayState.hwnd, trayState.hicon, trayState.ready = hwnd, hicon, true
		trayState.Unlock()
		var m msgW
		for {
			r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if r == 0 || r == ^uintptr(0) {
				break
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
		trayState.Lock()
		trayState.ready, trayState.hwnd = false, 0
		trayState.Unlock()
	}()
}

func platformNotify(title, body string) {
	trayState.Lock()
	hwnd, hicon, ready := trayState.hwnd, trayState.hicon, trayState.ready
	trayState.Unlock()
	if !ready {
		return
	}
	data := notifyIconDataW{HWnd: hwnd, UID: 1, UFlags: nifInfo | nifIcon, HIcon: hicon, DwInfoFlags: niifInfo}
	data.CbSize = uint32(unsafe.Sizeof(data))
	if t, err := syscall.UTF16FromString(title); err == nil {
		copy(data.SzInfoTitle[:], t)
	}
	if b, err := syscall.UTF16FromString(body); err == nil {
		copy(data.SzInfo[:], b)
	}
	data.UTimeoutOrVersion = 10000
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&data)))
}

// showTrayMenu pops the icon's right-click menu at the
// cursor and acts on the pick. It runs on the tray window's
// own message thread, which is what TrackPopupMenu with
// TPM_RETURNCMD needs: it blocks until the owner picks or
// dismisses, then hands back the item id.
func showTrayMenu(hwnd uintptr) {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)
	openText, _ := syscall.UTF16PtrFromString("Open APK Builder")
	quitText, _ := syscall.UTF16PtrFromString("Quit APK Builder")
	procAppendMenuW.Call(menu, mfString, idTrayOpen, uintptr(unsafe.Pointer(openText)))
	procAppendMenuW.Call(menu, mfString, idTrayQuit, uintptr(unsafe.Pointer(quitText)))
	// A popup menu owned by a background window only
	// dismisses and returns reliably when that window is the
	// foreground window first.
	procSetForegroundWnd.Call(hwnd)
	var pt pointW
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	cmd, _, _ := procTrackPopupMenu.Call(menu, tpmRightButton|tpmReturnCmd,
		uintptr(pt.X), uintptr(pt.Y), 0, hwnd, 0)
	switch cmd {
	case idTrayOpen:
		showAppWindow()
	case idTrayQuit:
		quitAppWindow()
	}
}

// platformStartSound plays the system's Asterisk sound —
// the owner's configured sound-scheme entry, at his volume,
// with no audio file bundled in the app.
func platformStartSound() {
	const mbIconAsterisk = 0x00000040
	procMessageBeep.Call(mbIconAsterisk)
}

func platformNotifyStop() {
	trayState.Lock()
	hwnd := trayState.hwnd
	trayState.Unlock()
	if hwnd != 0 {
		procPostMessageW.Call(hwnd, wmClose, 0, 0)
	}
}
