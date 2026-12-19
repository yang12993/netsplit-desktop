package tray

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"netsplit/internal/config"
)

var (
	user32                  = windows.NewLazySystemDLL("user32.dll")
	gdi32                   = windows.NewLazySystemDLL("gdi32.dll")
	shell32                 = windows.NewLazySystemDLL("shell32.dll")
	kernel32                = windows.NewLazySystemDLL("kernel32.dll")
	procRegisterClassExW    = user32.NewProc("RegisterClassExW")
	procCreateWindowExW     = user32.NewProc("CreateWindowExW")
	procDefWindowProcW      = user32.NewProc("DefWindowProcW")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessageW    = user32.NewProc("DispatchMessageW")
	procPostMessageW        = user32.NewProc("PostMessageW")
	procPostQuitMessage     = user32.NewProc("PostQuitMessage")
	procDestroyWindow       = user32.NewProc("DestroyWindow")
	procGetCursorPos        = user32.NewProc("GetCursorPos")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	procAppendMenuW         = user32.NewProc("AppendMenuW")
	procTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	procDestroyMenu         = user32.NewProc("DestroyMenu")
	procCreateIconIndirect  = user32.NewProc("CreateIconIndirect")
	procDestroyIcon         = user32.NewProc("DestroyIcon")
	procRegisterWindowMsgW  = user32.NewProc("RegisterWindowMessageW")
	procCreateDIBSection    = gdi32.NewProc("CreateDIBSection")
	procCreateBitmap        = gdi32.NewProc("CreateBitmap")
	procDeleteObject        = gdi32.NewProc("DeleteObject")
	procShellNotifyIconW    = shell32.NewProc("Shell_NotifyIconW")
	procGetModuleHandleW    = kernel32.NewProc("GetModuleHandleW")
)

const (
	wmDestroy      = 0x0002
	wmCommand      = 0x0111
	wmNull         = 0x0000
	wmUser         = 0x0400
	wmTrayCallback = wmUser + 101
	wmUpdateState  = wmUser + 102

	wmLButtonUp     = 0x0202
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205

	nimAdd        = 0x00000000
	nimModify     = 0x00000001
	nimDelete     = 0x00000002
	nimSetVersion = 0x00000004
	nifMessage    = 0x00000001
	nifIcon       = 0x00000002
	nifTip        = 0x00000004
	notifyIconV4  = 4

	mfString       = 0x00000000
	mfSeparator    = 0x00000800
	tpmBottomAlign = 0x0020
	tpmRightButton = 0x0002
	tpmReturnCmd   = 0x0100

	idOpenUI      = 1001
	idToggleWifi  = 1002
	idToggleProxy = 1003
	idQuit        = 1099
	idCopyProxy   = 1004
	idAppBase     = 2000
)

type State string

const (
	StateGreen  State = "green"  // proxy running + external ready
	StateOrange State = "orange" // proxy running + external unavailable
	StateGray   State = "gray"   // proxy stopped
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

type point struct{ x, y int32 }

type msgStruct struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
}

type notifyIconDataW struct {
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uTimeoutOrVer    uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     uintptr
}

type bitmapInfoHeader struct {
	biSize          uint32
	biWidth         int32
	biHeight        int32
	biPlanes        uint16
	biBitCount      uint16
	biCompression   uint32
	biSizeImage     uint32
	biXPelsPerMeter int32
	biYPelsPerMeter int32
	biClrUsed       uint32
	biClrImportant  uint32
}

type iconInfo struct {
	fIcon    int32
	xHotspot uint32
	yHotspot uint32
	hbmMask  uintptr
	hbmColor uintptr
}

type Callbacks struct {
	OnOpenUI      func()
	OnToggleWiFi  func()
	OnToggleProxy func()
	OnLaunchApp   func(appID string)
	OnCopyProxy   func()
	OnQuit        func()
	GetSnapshot   func() (State, string, bool, []config.CustomApp)
}

type Tray struct {
	cb             Callbacks
	mu             sync.Mutex
	hwnd           uintptr
	taskbarCreated uint32
	icons          map[State]uintptr
	curState       State
	curTip         string
}

var (
	globalTrayMu sync.Mutex
	globalTray   *Tray
)

func New(cb Callbacks) *Tray {
	return &Tray{
		cb:       cb,
		icons:    make(map[State]uintptr),
		curState: StateGray,
		curTip:   "NetSplit 双网分流助手",
	}
}

func (t *Tray) Update(state State, tooltip string) {
	t.mu.Lock()
	t.curState = state
	t.curTip = tooltip
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(hwnd, wmUpdateState, 0, 0)
	}
}

func (t *Tray) Stop() {
	t.mu.Lock()
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(hwnd, wmDestroy, 0, 0)
	}
}

func (t *Tray) Run() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	globalTrayMu.Lock()
	globalTray = t
	globalTrayMu.Unlock()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, _ := windows.UTF16PtrFromString("NetSplitTrayWindowClass")
	tbMsgName, _ := windows.UTF16PtrFromString("TaskbarCreated")
	tbMsg, _, _ := procRegisterWindowMsgW.Call(uintptr(unsafe.Pointer(tbMsgName)))
	t.taskbarCreated = uint32(tbMsg)

	t.icons[StateGreen] = buildStatusIcon(0xFF22C55E)
	t.icons[StateOrange] = buildStatusIcon(0xFFF59E0B)
	t.icons[StateGray] = buildStatusIcon(0xFF94A3B8)

	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		lpfnWndProc:   syscall.NewCallback(trayWndProc),
		hInstance:     hInst,
		lpszClassName: className,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	winName, _ := windows.UTF16PtrFromString("NetSplitTray")
	hwnd, _, err := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(winName)),
		0,
		0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowExW failed: %v", err)
	}

	t.mu.Lock()
	t.hwnd = hwnd
	t.mu.Unlock()

	t.notifyIcon(nimAdd)

	var m msgStruct
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}

	t.notifyIcon(nimDelete)
	for _, hIcon := range t.icons {
		if hIcon != 0 {
			_, _, _ = procDestroyIcon.Call(hIcon)
		}
	}
	return nil
}

func trayWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	globalTrayMu.Lock()
	t := globalTray
	globalTrayMu.Unlock()
	if t == nil {
		r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
		return r
	}

	if t.taskbarCreated != 0 && msg == t.taskbarCreated {
		t.notifyIcon(nimAdd)
		return 0
	}

	switch msg {
	case wmUpdateState:
		t.notifyIcon(nimModify)
		return 0
	case wmTrayCallback:
		ev := uint32(lParam & 0xFFFF)
		switch ev {
		case wmLButtonUp, wmLButtonDblClk:
			if t.cb.OnOpenUI != nil {
				go t.cb.OnOpenUI()
			}
		case wmRButtonUp:
			t.showContextMenu(hwnd)
		}
		return 0
	case wmCommand:
		t.handleMenuCommand(uint32(wParam & 0xFFFF))
		return 0
	case wmDestroy:
		_, _, _ = procDestroyWindow.Call(hwnd)
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	}

	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func (t *Tray) notifyIcon(action uint32) {
	t.mu.Lock()
	hwnd := t.hwnd
	state := t.curState
	tip := t.curTip
	icon := t.icons[state]
	t.mu.Unlock()
	if hwnd == 0 {
		return
	}

	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifMessage | nifIcon | nifTip
	nid.uCallbackMessage = wmTrayCallback
	nid.hIcon = icon
	nid.uTimeoutOrVer = notifyIconV4

	tipU16, _ := windows.UTF16FromString(tip)
	copy(nid.szTip[:len(nid.szTip)-1], tipU16)

	_, _, _ = procShellNotifyIconW.Call(uintptr(action), uintptr(unsafe.Pointer(&nid)))
}

func appendMenuString(hMenu uintptr, id uint32, text string) {
	p, _ := windows.UTF16PtrFromString(text)
	_, _, _ = procAppendMenuW.Call(hMenu, mfString, uintptr(id), uintptr(unsafe.Pointer(p)))
}

func appendMenuSep(hMenu uintptr) {
	_, _, _ = procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
}

func (t *Tray) showContextMenu(hwnd uintptr) {
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	var proxyRunning bool
	var apps []config.CustomApp
	if t.cb.GetSnapshot != nil {
		_, _, proxyRunning, apps = t.cb.GetSnapshot()
	}

	appendMenuString(hMenu, idOpenUI, "打开 NetSplit 主界面")
	appendMenuSep(hMenu)
	appendMenuString(hMenu, idToggleWifi, "一键切换 Wi-Fi (office ↔ R)")
	if proxyRunning {
		appendMenuString(hMenu, idToggleProxy, "停止分流代理")
	} else {
		appendMenuString(hMenu, idToggleProxy, "启动分流代理")
	}
	if len(apps) > 0 {
		appendMenuSep(hMenu)
		for i, app := range apps {
			if i >= 12 {
				break
			}
			appendMenuString(hMenu, uint32(idAppBase+i), "启动 "+app.Name)
		}
	}
	appendMenuSep(hMenu)
	appendMenuString(hMenu, idCopyProxy, "复制代理命令")
	appendMenuSep(hMenu)
	appendMenuString(hMenu, idQuit, "退出 NetSplit")

	var pt point
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = procSetForegroundWindow.Call(hwnd)
	cmd, _, _ := procTrackPopupMenu.Call(
		hMenu,
		tpmBottomAlign|tpmRightButton|tpmReturnCmd,
		uintptr(pt.x),
		uintptr(pt.y),
		0,
		hwnd,
		0,
	)
	_, _, _ = procPostMessageW.Call(hwnd, wmNull, 0, 0)
	if cmd != 0 {
		t.handleMenuCommand(uint32(cmd))
	}
}

func (t *Tray) handleMenuCommand(id uint32) {
	switch id {
	case idOpenUI:
		if t.cb.OnOpenUI != nil {
			go t.cb.OnOpenUI()
		}
	case idToggleWifi:
		if t.cb.OnToggleWiFi != nil {
			go t.cb.OnToggleWiFi()
		}
	case idToggleProxy:
		if t.cb.OnToggleProxy != nil {
			go t.cb.OnToggleProxy()
		}
	case idCopyProxy:
		if t.cb.OnCopyProxy != nil {
			go t.cb.OnCopyProxy()
		}
	case idQuit:
		if t.cb.OnQuit != nil {
			go t.cb.OnQuit()
		}
	default:
		if id >= idAppBase && t.cb.GetSnapshot != nil && t.cb.OnLaunchApp != nil {
			idx := int(id - idAppBase)
			_, _, _, apps := t.cb.GetSnapshot()
			if idx >= 0 && idx < len(apps) {
				appID := apps[idx].ID
				go t.cb.OnLaunchApp(appID)
			}
		}
	}
}

// buildStatusIcon renders a crisp 32x32 ARGB rounded-square NetSplit badge with a status dot.
func buildStatusIcon(dotARGB uint32) uintptr {
	const size = 32
	bmi := bitmapInfoHeader{
		biSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		biWidth:       size,
		biHeight:      -size, // top-down
		biPlanes:      1,
		biBitCount:    32,
		biCompression: 0, // BI_RGB
	}
	var bits unsafe.Pointer
	hBmpColor, _, _ := procCreateDIBSection.Call(0, uintptr(unsafe.Pointer(&bmi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hBmpColor == 0 || bits == nil {
		return 0
	}
	defer procDeleteObject.Call(hBmpColor)

	pixels := unsafe.Slice((*uint32)(bits), size*size)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			// Rounded square mask (radius 7)
			dx := 0
			dy := 0
			if x < 7 {
				dx = 7 - x
			} else if x > size-8 {
				dx = x - (size - 8)
			}
			if y < 7 {
				dy = 7 - y
			} else if y > size-8 {
				dy = y - (size - 8)
			}
			if dx*dx+dy*dy > 7*7 {
				pixels[y*size+x] = 0x00000000
				continue
			}

			// Gradient blue background (#2563EB -> #1D4ED8)
			var col uint32 = 0xFF2563EB
			if y > 16 {
				col = 0xFF1D4ED8
			}

			// Draw stylized split "N" / dual-branch glyph in crisp white
			isGlyph := (x >= 7 && x <= 10 && y >= 8 && y <= 23) ||
				(x >= 21 && x <= 24 && y >= 8 && y <= 23) ||
				(x >= 10 && x <= 21 && abs(y-(8+(x-10)*14/11)) <= 2)
			if isGlyph {
				col = 0xFFFFFFFF
			}

			// Bottom-right status indicator dot (center 24,24 radius 5 with white ring radius 6.5)
			ddx := x - 24
			ddy := y - 24
			d2 := ddx*ddx + ddy*ddy
			if d2 <= 22 {
				col = dotARGB
			} else if d2 <= 42 {
				col = 0xFFFFFFFF
			}
			pixels[y*size+x] = col
		}
	}

	hBmpMask, _, _ := procCreateBitmap.Call(size, size, 1, 1, 0)
	if hBmpMask == 0 {
		return 0
	}
	defer procDeleteObject.Call(hBmpMask)

	ii := iconInfo{
		fIcon:    1,
		hbmMask:  hBmpMask,
		hbmColor: hBmpColor,
	}
	hIcon, _, _ := procCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	return hIcon
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
