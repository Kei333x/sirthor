package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// iconResourceID is the RT_GROUP_ICON #1 in rsrc_windows_amd64.syso (see tools/README.md).
const iconResourceID = 1

var (
	procShellNotifyIconW         = modShell32.NewProc("Shell_NotifyIconW")
	procRegisterClassExW         = modUser32.NewProc("RegisterClassExW")
	procUnregisterClassW         = modUser32.NewProc("UnregisterClassW")
	procCreateWindowExW          = modUser32.NewProc("CreateWindowExW")
	procDefWindowProcW           = modUser32.NewProc("DefWindowProcW")
	procDestroyWindow            = modUser32.NewProc("DestroyWindow")
	procLoadImageW               = modUser32.NewProc("LoadImageW")
	procDestroyIcon              = modUser32.NewProc("DestroyIcon")
	procGetSystemMetrics         = modUser32.NewProc("GetSystemMetrics")
	procRegisterWindowMessageW   = modUser32.NewProc("RegisterWindowMessageW")
	procCreatePopupMenu          = modUser32.NewProc("CreatePopupMenu")
	procAppendMenuW              = modUser32.NewProc("AppendMenuW")
	procSetMenuDefaultItem       = modUser32.NewProc("SetMenuDefaultItem")
	procTrackPopupMenu           = modUser32.NewProc("TrackPopupMenu")
	procDestroyMenu              = modUser32.NewProc("DestroyMenu")
	procPostMessageW             = modUser32.NewProc("PostMessageW")
	procSetWindowLongPtrW        = modUser32.NewProc("SetWindowLongPtrW")
	procCallWindowProcW          = modUser32.NewProc("CallWindowProcW")
	procIsWindowVisible          = modUser32.NewProc("IsWindowVisible")
	procIsIconic                 = modUser32.NewProc("IsIconic")
	procSetWindowPos             = modUser32.NewProc("SetWindowPos")
	procGetDpiForSystem          = modUser32.NewProc("GetDpiForSystem")
	procAllowSetForegroundWindow = modUser32.NewProc("AllowSetForegroundWindow")
)

const (
	wmNull            = 0x0000
	wmClose           = 0x0010
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	wmContextMenu     = 0x007B
	wmCommand         = 0x0111
	wmLButtonDbl      = 0x0203
	wmDpiChanged      = 0x02E0
	wmTray            = 0x8001 // WM_APP+1: WM_APP itself is go-webview2's dispatch message

	ninSelect           = 0x0400
	ninKeySelect        = 0x0401
	ninBalloonUserClick = 0x0405

	nimAdd, nimModify, nimDelete, nimSetVersion = 0, 1, 2, 4
	nifMessage, nifIcon, nifTip, nifInfo        = 0x01, 0x02, 0x04, 0x10
	nifShowTip                                  = 0x80
	niifUser, niifLargeIcon                     = 0x04, 0x20
	notifyIconVersion4                          = 4

	swHide, swShow, swRestore = 0, 5, 9

	idOpen = 1
	idExit = 2
)

type notifyIconData struct {
	Size            uint32
	Wnd             uintptr
	ID              uint32
	Flags           uint32
	CallbackMessage uint32
	Icon            uintptr
	Tip             [128]uint16
	State           uint32
	StateMask       uint32
	Info            [256]uint16
	Version         uint32 // union with uTimeout
	InfoTitle       [64]uint16
	InfoFlags       uint32
	GUIDItem        windows.GUID
	BalloonIcon     uintptr
}

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   windows.Handle
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

// tray owns the notification-area icon. All its methods run on the UI thread: the window procs
// are called from go-webview2's message loop, and other goroutines reach it via w.Dispatch.
type tray struct {
	main           uintptr // the webview's top-level window
	hwnd           uintptr // hidden window that receives the icon's messages
	inst           windows.Handle
	icon, bigIcon  uintptr
	classed        bool // the window class is registered
	taskbarCreated uintptr
	added          bool
	hinted         bool
	quitting       bool
}

// The window procs are plain callbacks without context, and there is a single tray.
var activeTray *tray

// mainWindow is the webview's window, subclassed by subclassMainWindow. UI thread only.
var mainWindow struct {
	hwnd, prevProc uintptr
	endSession     func()
}

const trayClass = "SirThorTray"

// subclassMainWindow routes the main window's messages through mainWndProc: the close button can
// then hide it to the tray, and endSession runs when Windows ends the session. An app built with
// -H windowsgui gets no signal at logoff or shutdown, only these window messages.
func subclassMainWindow(hwnd uintptr, endSession func()) error {
	mainWindow.hwnd, mainWindow.endSession = hwnd, endSession
	const gwlpWndProc = ^uintptr(3) // -4
	prev, _, err := procSetWindowLongPtrW.Call(hwnd, gwlpWndProc, windows.NewCallback(mainWndProc))
	if prev == 0 {
		mainWindow.hwnd, mainWindow.endSession = 0, nil
		return err
	}
	mainWindow.prevProc = prev
	return nil
}

// newTray adds the icon. The close button hides the window to the tray only if the main window
// is subclassed too.
func newTray(main uintptr) (*tray, error) {
	t := &tray{main: main}
	if err := windows.GetModuleHandleEx(0, nil, &t.inst); err != nil {
		return nil, err
	}
	t.icon = loadAppIcon(t.inst, 49, 50)    // SM_CXSMICON, SM_CYSMICON
	t.bigIcon = loadAppIcon(t.inst, 11, 12) // SM_CXICON, SM_CYICON

	cls, _ := windows.UTF16PtrFromString(trayClass)
	wc := wndClassEx{Instance: t.inst, ClassName: cls, WndProc: windows.NewCallback(trayWndProc)}
	wc.Size = uint32(unsafe.Sizeof(wc))
	if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		t.Close()
		return nil, err
	}
	t.classed = true
	// A hidden top-level window rather than a message-only one: only top-level windows get the
	// TaskbarCreated broadcast, and the popup menu needs an owner that can take the foreground.
	const wsExToolWindow, wsPopup = 0x80, 0x80000000
	title, _ := windows.UTF16PtrFromString("SirThor")
	h, _, err := procCreateWindowExW.Call(wsExToolWindow, uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(title)),
		wsPopup, 0, 0, 0, 0, 0, 0, uintptr(t.inst), 0)
	if h == 0 {
		t.Close()
		return nil, err
	}
	t.hwnd = h
	msg, _ := windows.UTF16PtrFromString("TaskbarCreated")
	t.taskbarCreated, _, _ = procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(msg)))
	activeTray = t
	t.add()
	return t, nil
}

func loadAppIcon(inst windows.Handle, smX, smY uintptr) uintptr {
	cx, _, _ := procGetSystemMetrics.Call(smX)
	cy, _, _ := procGetSystemMetrics.Call(smY)
	const imageIcon = 1
	h, _, _ := procLoadImageW.Call(uintptr(inst), iconResourceID, imageIcon, cx, cy, 0)
	return h
}

// utf16z converts s for a fixed-size, NUL-terminated field.
func utf16z(s string) []uint16 {
	u, _ := windows.UTF16FromString(s)
	return u
}

func (t *tray) data() notifyIconData {
	d := notifyIconData{Wnd: t.hwnd, ID: 1}
	d.Size = uint32(unsafe.Sizeof(d))
	return d
}

func (t *tray) add() {
	d := t.data()
	d.Flags = nifMessage | nifIcon | nifTip | nifShowTip
	d.CallbackMessage = wmTray
	d.Icon = t.icon
	copy(d.Tip[:len(d.Tip)-1], utf16z("SirThor"))
	if r, _, _ := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&d))); r == 0 {
		return
	}
	d.Version = notifyIconVersion4
	procShellNotifyIconW.Call(nimSetVersion, uintptr(unsafe.Pointer(&d)))
	t.added = true
}

func (t *tray) remove() {
	if !t.added {
		return
	}
	d := t.data()
	procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&d)))
	t.added = false
}

func (t *tray) notify(title, text string) {
	d := t.data()
	d.Flags = nifInfo
	copy(d.InfoTitle[:len(d.InfoTitle)-1], utf16z(title))
	copy(d.Info[:len(d.Info)-1], utf16z(text))
	d.InfoFlags = niifUser
	if t.bigIcon != 0 {
		d.InfoFlags |= niifLargeIcon
		d.BalloonIcon = t.bigIcon
	}
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&d)))
}

// Close removes the icon and frees what newTray created, also after a partial failure. It is
// safe to call more than once and on a nil tray.
func (t *tray) Close() {
	if t == nil {
		return
	}
	t.remove()
	if t.hwnd != 0 {
		procDestroyWindow.Call(t.hwnd)
		t.hwnd = 0
	}
	if t.classed {
		cls, _ := windows.UTF16PtrFromString(trayClass)
		procUnregisterClassW.Call(uintptr(unsafe.Pointer(cls)), uintptr(t.inst))
		t.classed = false
	}
	for _, h := range []*uintptr{&t.icon, &t.bigIcon} {
		if *h != 0 {
			procDestroyIcon.Call(*h)
			*h = 0
		}
	}
}

func (t *tray) hide() {
	procShowWindow.Call(t.main, swHide)
	if !t.hinted {
		t.hinted = true
		t.notify("SirThor", "SirThor is still running in the system tray. To quit, choose Exit from the icon's menu.")
	}
}

// show brings the main window back from the tray, from the taskbar or from behind other windows.
func (t *tray) show() {
	showMainWindow(t.main)
}

func showMainWindow(hwnd uintptr) {
	if v, _, _ := procIsWindowVisible.Call(hwnd); v == 0 {
		procShowWindow.Call(hwnd, swShow)
	}
	if ic, _, _ := procIsIconic.Call(hwnd); ic != 0 {
		procShowWindow.Call(hwnd, swRestore)
	}
	procSetForegroundWindow.Call(hwnd)
}

// quit closes the main window for real, so w.Run returns and main's deferred cleanup runs.
func (t *tray) quit() {
	t.quitting = true
	t.remove()
	procPostMessageW.Call(t.main, wmClose, 0, 0)
}

func (t *tray) command(id uintptr) {
	switch id {
	case idOpen:
		t.show()
	case idExit:
		t.quit()
	}
}

func (t *tray) menu(x, y int16) {
	m, _, _ := procCreatePopupMenu.Call()
	if m == 0 {
		return
	}
	defer procDestroyMenu.Call(m)
	const mfString, mfSeparator = 0x0, 0x800
	open, _ := windows.UTF16PtrFromString("Open SirThor")
	exit, _ := windows.UTF16PtrFromString("Exit")
	procAppendMenuW.Call(m, mfString, idOpen, uintptr(unsafe.Pointer(open)))
	procAppendMenuW.Call(m, mfSeparator, 0, 0)
	procAppendMenuW.Call(m, mfString, idExit, uintptr(unsafe.Pointer(exit)))
	procSetMenuDefaultItem.Call(m, idOpen, 0)
	// Without the foreground the menu would not close when the user clicks elsewhere (KB135788).
	procSetForegroundWindow.Call(t.hwnd)
	const tpmRightButton, tpmBottomAlign, tpmNoNotify, tpmReturnCmd = 0x2, 0x20, 0x80, 0x100
	cmd, _, _ := procTrackPopupMenu.Call(m, tpmRightButton|tpmBottomAlign|tpmNoNotify|tpmReturnCmd,
		uintptr(int(x)), uintptr(int(y)), 0, t.hwnd, 0)
	procPostMessageW.Call(t.hwnd, wmNull, 0, 0)
	t.command(cmd)
}

func trayWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	t := activeTray
	if t != nil && hwnd == t.hwnd {
		switch {
		case msg == wmTray:
			// NOTIFYICON_VERSION_4: the event is in LOWORD(lParam), the anchor point in wParam.
			switch lp & 0xffff {
			case ninSelect, ninKeySelect, wmLButtonDbl, ninBalloonUserClick:
				t.show()
			case wmContextMenu:
				t.menu(int16(wp), int16(wp>>16))
			}
			return 0
		case msg == wmCommand:
			t.command(wp & 0xffff)
			return 0
		case msg == t.taskbarCreated && msg != 0:
			// Explorer restarted and forgot every icon.
			t.added = false
			if !t.quitting {
				t.add()
			}
			return 0
		}
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

func mainWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	m := &mainWindow
	if hwnd != m.hwnd || m.prevProc == 0 {
		r, _, _ := procDefWindowProcW.Call(hwnd, msg, wp, lp)
		return r
	}
	switch msg {
	case wmQueryEndSession:
		return 1 // nothing to save that needs asking the user
	case wmEndSession:
		// wParam is FALSE when the shutdown was cancelled. Otherwise the process may be ended as
		// soon as this returns, and main's deferred cleanup would never run.
		if wp != 0 && m.endSession != nil {
			// endSession exits the process: the icon would stay in the tray until hovered.
			if t := activeTray; t != nil {
				t.remove()
			}
			m.endSession()
		}
		return 0
	case wmClose:
		// Without an icon (Explorer not running) a hidden window could not be reached
		// again, so the close button then quits as usual.
		if t := activeTray; t != nil && !t.quitting && t.added {
			t.hide()
			return 0
		}
	case wmDpiChanged:
		// Per-monitor DPI awareness: Windows suggests the new rectangle, the app applies it.
		r := *(**windows.Rect)(unsafe.Pointer(&lp)) // lp points to a RECT owned by the system
		const swpNoZOrder, swpNoActivate = 0x4, 0x10
		procSetWindowPos.Call(hwnd, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top),
			swpNoZOrder|swpNoActivate)
		return 0
	}
	r, _, _ := procCallWindowProcW.Call(m.prevProc, hwnd, msg, wp, lp)
	return r
}

// dpiScaled converts a size in 96-DPI pixels to the system DPI: the manifest declares
// per-monitor awareness, so window sizes are in physical pixels.
func dpiScaled(px uint) uint {
	if procGetDpiForSystem.Find() != nil {
		return px
	}
	dpi, _, _ := procGetDpiForSystem.Call()
	if dpi == 0 {
		return px
	}
	return px * uint(dpi) / 96
}

// allowAnyForeground lets the running instance come to the front when this second instance
// hands it a magnet link or asks it to show: only the process that received the last input may
// grant that.
func allowAnyForeground() {
	const asfwAny = ^uintptr(0)
	procAllowSetForegroundWindow.Call(asfwAny)
}
