//go:build windows

package tray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/htcondor/htc-fleet/internal/glance"
	"github.com/htcondor/htc-fleet/windows/service"
	"github.com/htcondor/htc-fleet/windows/winsvc"
	"github.com/htcondor/htc-fleet/windows/wsl"
)

var (
	user32                          = windows.NewLazySystemDLL("user32.dll")
	procRegisterClassExW            = user32.NewProc("RegisterClassExW")
	procCreateWindowExW             = user32.NewProc("CreateWindowExW")
	procDefWindowProcW              = user32.NewProc("DefWindowProcW")
	procDestroyWindow               = user32.NewProc("DestroyWindow")
	procGetMessageW                 = user32.NewProc("GetMessageW")
	procTranslateMessage            = user32.NewProc("TranslateMessage")
	procDispatchMessageW            = user32.NewProc("DispatchMessageW")
	procPostMessageW                = user32.NewProc("PostMessageW")
	procPostQuitMessage             = user32.NewProc("PostQuitMessage")
	procRegisterWindowMessageW      = user32.NewProc("RegisterWindowMessageW")
	procChangeWindowMessageFilterEx = user32.NewProc("ChangeWindowMessageFilterEx")
	procCreatePopupMenu             = user32.NewProc("CreatePopupMenu")
	procAppendMenuW                 = user32.NewProc("AppendMenuW")
	procSetMenuDefaultItem          = user32.NewProc("SetMenuDefaultItem")
	procTrackPopupMenuEx            = user32.NewProc("TrackPopupMenuEx")
	procDestroyMenu                 = user32.NewProc("DestroyMenu")
	procSetForegroundWindow         = user32.NewProc("SetForegroundWindow")
	procAllowSetForegroundWindow    = user32.NewProc("AllowSetForegroundWindow")
	procGetCursorPos                = user32.NewProc("GetCursorPos")
	procFindWindowW                 = user32.NewProc("FindWindowW")
	procSetTimer                    = user32.NewProc("SetTimer")
	procKillTimer                   = user32.NewProc("KillTimer")
	procLoadImageW                  = user32.NewProc("LoadImageW")
	procDestroyIcon                 = user32.NewProc("DestroyIcon")
	procGetSystemMetrics            = user32.NewProc("GetSystemMetrics")
	shell32                         = windows.NewLazySystemDLL("shell32.dll")
	procShellNotifyIconW            = shell32.NewProc("Shell_NotifyIconW")
	comctl32                        = windows.NewLazySystemDLL("comctl32.dll")
	procLoadIconMetric              = comctl32.NewProc("LoadIconMetric")
	kernel32                        = windows.NewLazySystemDLL("kernel32.dll")
	procGetModuleHandleW            = kernel32.NewProc("GetModuleHandleW")
	procRegisterApplicationRestart  = kernel32.NewProc("RegisterApplicationRestart")
)

// From winuser.h, shellapi.h and commctrl.h.
const (
	wmNull            = 0x0000
	wmDestroy         = 0x0002
	wmClose           = 0x0010
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	wmSettingChange   = 0x001a
	wmContextMenu     = 0x007b
	wmDisplayChange   = 0x007e
	wmTimer           = 0x0113
	wmDPIChanged      = 0x02e0
	wmApp             = 0x8000
	ninSelect         = 0x0400
	ninKeySelect      = 0x0401

	nimAdd        = 0
	nimModify     = 1
	nimDelete     = 2
	nimSetVersion = 4
	nifMessage    = 0x01
	nifIcon       = 0x02
	nifTip        = 0x04
	nifShowTip    = 0x80
	nifVersion4   = 4

	mfString    = 0x0000
	mfGrayed    = 0x0001
	mfChecked   = 0x0008
	mfSeparator = 0x0800

	tpmRightButton = 0x0002
	tpmNoNotify    = 0x0080
	tpmReturnCmd   = 0x0100

	wsExToolWindow = 0x00000080
	imageIcon      = 1
	smCxSmIcon     = 49
	limSmall       = 0
	msgfltAllow    = 1
	swShowNormal   = 1
	mbIconWarning  = 0x30
	mbSetForegrnd  = 0x10000

	restartNoCrash  = 1
	restartNoHang   = 2
	restartNoReboot = 8
)

// The tray's own messages, and its timer.
const (
	wmTray   = wmApp + 1 // from the icon
	wmShow   = wmApp + 2 // another start of the program: show the menu
	wmGlance = wmApp + 3 // the service answered
	wmDone   = wmApp + 4 // a pause or resume ended
	timerAdd = 1         // tries again to add the icon
	iconID   = 1
)

const (
	className = "HTC Fleet tray"
	mutexName = `Local\HTC Fleet tray`
	caption   = "HTC Fleet"
)

// How often the tray asks the service: every pollEvery, and less often, up
// to maxPoll, while the service does not run.
const (
	pollEvery = 5 * time.Second
	maxPoll   = time.Minute
)

// app is the running tray. Its fields but view, failure and poke belong to
// the thread of its window.
type app struct {
	hwnd           uintptr
	instance       uintptr
	taskbarCreated uintptr
	added          bool
	icon           uintptr
	shownIcon      uint16
	shownTip       string
	light          bool

	poke chan struct{}

	mu      sync.Mutex
	view    View
	failure string // what went wrong with the last pause or resume
}

// current is the tray that the window procedure serves: one per process.
var current *app

// Run is the program: it shows the icon until the person quits it, or
// Windows ends. With SignInArg, as Windows starts it at sign-in, it ends at
// once when the person turned Open at sign-in off.
func Run(args []string) int {
	signIn := slices.Contains(args, SignInArg)
	if signIn && !openAtSignIn() {
		return 0
	}
	runtime.LockOSThread()
	name, err := windows.UTF16PtrFromString(mutexName)
	if err != nil {
		return 1
	}
	mutex, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if mutex != 0 {
			_ = windows.CloseHandle(mutex)
		}
		if !signIn {
			showOther()
		}
		return 0
	}
	if err != nil {
		message(0, "HTC Fleet cannot start: "+err.Error())
		return 1
	}
	defer func() { _ = windows.CloseHandle(mutex) }()
	// After an update replaced the program, Windows Installer starts it
	// again.
	_, _, _ = procRegisterApplicationRestart.Call(0, restartNoCrash|restartNoHang|restartNoReboot)

	a := &app{poke: make(chan struct{}, 1), light: lightTaskbar()}
	a.view.OpenAtSignIn = openAtSignIn()
	current = a
	if err := a.window(); err != nil {
		message(0, "HTC Fleet cannot start: "+err.Error())
		return 1
	}
	a.addIcon()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.poll(ctx)
	var m msg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 { //nolint:gosec // BOOL, or -1
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	return 0
}

// showOther has the tray that already runs in this session show its menu.
func showOther() {
	cls, err := windows.UTF16PtrFromString(className)
	if err != nil {
		return
	}
	hwnd, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(cls)), 0)
	if hwnd == 0 {
		return
	}
	var pid uint32
	if _, err := windows.GetWindowThreadProcessId(windows.HWND(hwnd), &pid); err == nil {
		_, _, _ = procAllowSetForegroundWindow.Call(uintptr(pid))
	}
	_, _, _ = procPostMessageW.Call(hwnd, wmShow, 0, 0)
}

// window makes the tray's window: a top-level window that is never shown,
// so that it hears TaskbarCreated and Windows' end, which a message-only
// window does not.
func (a *app) window() error {
	h, _, _ := procGetModuleHandleW.Call(0)
	a.instance = h
	cls, err := windows.UTF16PtrFromString(className)
	if err != nil {
		return err
	}
	wc := wndClassEx{wndProc: windows.NewCallback(wndProc), instance: a.instance, className: cls}
	wc.size = uint32(unsafe.Sizeof(wc))
	if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return err
	}
	hwnd, _, err := procCreateWindowExW.Call(wsExToolWindow, uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(cls)),
		0, 0, 0, 0, 0, 0, 0, a.instance, 0)
	if hwnd == 0 {
		return err
	}
	a.hwnd = hwnd
	tc, err := windows.UTF16PtrFromString("TaskbarCreated")
	if err != nil {
		return err
	}
	a.taskbarCreated, _, _ = procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(tc)))
	if a.taskbarCreated != 0 {
		_, _, _ = procChangeWindowMessageFilterEx.Call(hwnd, a.taskbarCreated, msgfltAllow, 0)
	}
	return nil
}

func wndProc(hwnd, m, wParam, lParam uintptr) uintptr {
	a := current
	if a == nil || a.hwnd == 0 {
		r, _, _ := procDefWindowProcW.Call(hwnd, m, wParam, lParam)
		return r
	}
	if m == a.taskbarCreated && m != 0 {
		// Explorer started again: its icons are gone.
		a.added = false
		a.addIcon()
		return 0
	}
	switch m {
	case wmTray:
		switch lParam & 0xffff {
		case wmContextMenu, ninSelect, ninKeySelect:
			a.showMenu(int32(int16(wParam&0xffff)), int32(int16((wParam>>16)&0xffff))) //nolint:gosec // the anchor's coordinates
		}
		return 0
	case wmShow:
		var pt [2]int32
		_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
		a.showMenu(pt[0], pt[1])
		return 0
	case wmGlance:
		a.update()
		return 0
	case wmDone:
		a.mu.Lock()
		failure := a.failure
		a.failure = ""
		a.mu.Unlock()
		if failure != "" {
			message(a.hwnd, "That did not work. "+failure)
		}
		a.refresh()
		return 0
	case wmTimer:
		if wParam == timerAdd {
			a.addIcon()
		}
		return 0
	case wmSettingChange, wmDisplayChange, wmDPIChanged:
		// The taskbar's colors, or the icons' size, may have changed.
		a.light = lightTaskbar()
		a.shownIcon = 0
		a.update()
	case wmQueryEndSession:
		return 1
	case wmEndSession:
		// Windows ends, or an installer's Restart Manager closes the
		// program to replace it.
		if wParam != 0 {
			_, _, _ = procDestroyWindow.Call(hwnd)
		}
		return 0
	case wmClose:
		_, _, _ = procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		a.removeIcon()
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, m, wParam, lParam)
	return r
}

// snapshot is the tray's view at the moment.
func (a *app) snapshot() View {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.view
}

// notifyData is the icon's NOTIFYICONDATAW, with flags.
func (a *app) notifyData(flags uint32) *notifyIconData {
	n := &notifyIconData{wnd: a.hwnd, id: iconID, flags: flags, callbackMessage: wmTray, icon: a.icon}
	n.size = uint32(unsafe.Sizeof(*n))
	tip, err := windows.UTF16FromString(a.shownTip)
	if err == nil {
		copy(n.tip[:len(n.tip)-1], tip)
	}
	return n
}

func shellNotify(op uintptr, n *notifyIconData) bool {
	r, _, _ := procShellNotifyIconW.Call(op, uintptr(unsafe.Pointer(n)))
	return r != 0
}

// addIcon adds the icon to the notification area, or tries again in a
// moment: at sign-in the taskbar may not be there yet.
func (a *app) addIcon() {
	if a.added {
		return
	}
	a.shownIcon = 0
	a.loadIcon()
	if !shellNotify(nimAdd, a.notifyData(nifMessage|nifIcon|nifTip|nifShowTip)) {
		_, _, _ = procSetTimer.Call(a.hwnd, timerAdd, 2000, 0)
		return
	}
	_, _, _ = procKillTimer.Call(a.hwnd, timerAdd)
	n := a.notifyData(0)
	n.version = nifVersion4
	shellNotify(nimSetVersion, n)
	a.added = true
}

func (a *app) removeIcon() {
	if a.added {
		shellNotify(nimDelete, a.notifyData(0))
		a.added = false
	}
}

// loadIcon loads the icon and tooltip for the view, if they changed, and
// says whether they did.
func (a *app) loadIcon() bool {
	v := a.snapshot()
	id := IconID(State(v), a.light)
	tip := Tooltip(v)
	changed := tip != a.shownTip
	a.shownTip = tip
	if id == a.shownIcon {
		return changed
	}
	var h uintptr
	if hr, _, _ := procLoadIconMetric.Call(a.instance, uintptr(id), limSmall, uintptr(unsafe.Pointer(&h))); int32(hr) < 0 || h == 0 { //nolint:gosec // an HRESULT
		cx, _, _ := procGetSystemMetrics.Call(smCxSmIcon)
		h, _, _ = procLoadImageW.Call(a.instance, uintptr(id), imageIcon, cx, cx, 0)
	}
	if h == 0 {
		return changed
	}
	if a.icon != 0 {
		_, _, _ = procDestroyIcon.Call(a.icon)
	}
	a.icon, a.shownIcon = h, id
	return true
}

// update shows the view in the icon and its tooltip.
func (a *app) update() {
	if !a.loadIcon() || !a.added {
		return
	}
	if !shellNotify(nimModify, a.notifyData(nifIcon|nifTip|nifShowTip)) {
		// The icon is gone, as when Explorer ended.
		a.added = false
		a.addIcon()
	}
}

// refresh has the poller ask the service now.
func (a *app) refresh() {
	select {
	case a.poke <- struct{}{}:
	default:
	}
}

// showMenu shows the menu at x, y and does what the person chooses.
func (a *app) showMenu(x, y int32) {
	a.refresh()
	v := a.snapshot()
	items := Menu(v)
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer func() { _, _, _ = procDestroyMenu.Call(menu) }()
	for i, it := range items {
		if it.Separator {
			_, _, _ = procAppendMenuW.Call(menu, mfSeparator, 0, 0)
			continue
		}
		flags := uintptr(mfString)
		if it.Action == None {
			flags |= mfGrayed
		}
		if it.Checked {
			flags |= mfChecked
		}
		text, err := windows.UTF16PtrFromString(MenuText(it.Text))
		if err != nil {
			continue
		}
		_, _, _ = procAppendMenuW.Call(menu, flags, uintptr(i+1), uintptr(unsafe.Pointer(text)))
		if it.Bold {
			_, _, _ = procSetMenuDefaultItem.Call(menu, uintptr(i+1), 0)
		}
	}
	// The menu closes when the person clicks elsewhere only if the window
	// is in the foreground.
	_, _, _ = procSetForegroundWindow.Call(a.hwnd)
	cmd, _, _ := procTrackPopupMenuEx.Call(menu, tpmRightButton|tpmReturnCmd|tpmNoNotify,
		uintptr(x), uintptr(y), a.hwnd, 0) //nolint:gosec // screen coordinates, passed as Windows takes them
	_, _, _ = procPostMessageW.Call(a.hwnd, wmNull, 0, 0)
	if cmd == 0 || int(cmd) > len(items) {
		return
	}
	a.do(items[cmd-1].Action, v)
}

// do carries out a menu's action.
func (a *app) do(action Action, v View) {
	switch action {
	case None:
	case OpenPage:
		if v.Glance == nil {
			return
		}
		if page := MachinePage(v.Glance); page != "" {
			if err := shellExecute("open", page, ""); err != nil {
				message(a.hwnd, "The machine page could not be opened: "+err.Error())
			}
		}
	case Pause, Resume:
		command := map[Action]string{Pause: "pause", Resume: "resume"}[action]
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			lines, code, err := control(ctx, command)
			failure := ""
			switch {
			case err != nil:
				failure = Failure([]string{err.Error()}, 1)
			case code != 0:
				failure = Failure(lines, code)
			}
			a.mu.Lock()
			a.failure = failure
			a.mu.Unlock()
			_, _, _ = procPostMessageW.Call(a.hwnd, wmDone, 0, 0)
		}()
	case Connect:
		program, err := program()
		if err == nil {
			err = shellExecute("runas", program, "connect -window")
		}
		switch {
		case errors.Is(err, windows.ERROR_CANCELLED):
			// The person said no to Windows' question for an administrator.
		case err != nil:
			message(a.hwnd, "Connect this PC could not start: "+err.Error())
		}
		a.refresh()
	case OpenAtSignIn:
		on := !v.OpenAtSignIn
		if err := setOpenAtSignIn(on); err != nil {
			message(a.hwnd, "Open at sign-in could not be changed: "+err.Error())
			return
		}
		a.mu.Lock()
		a.view.OpenAtSignIn = on
		a.mu.Unlock()
	case Quit:
		_, _, _ = procDestroyWindow.Call(a.hwnd)
	}
}

// poll asks the service how the PC stands until ctx ends: every pollEvery,
// at once when poked, and less often while the service does not run.
func (a *app) poll(ctx context.Context) {
	wait := pollEvery
	for {
		v := ask(ctx)
		a.mu.Lock()
		v.OpenAtSignIn = a.view.OpenAtSignIn
		a.view = v
		a.mu.Unlock()
		_, _, _ = procPostMessageW.Call(a.hwnd, wmGlance, 0, 0)
		if v.NotRunning {
			wait = min(2*wait, maxPoll)
		} else {
			wait = pollEvery
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-a.poke:
			t.Stop()
		case <-t.C:
		}
	}
}

// askTime bounds a glance: longer than the service waits for htc-zygote's.
const askTime = service.GlanceTime + 5*time.Second

// ask asks the service how the PC stands for this user.
func ask(ctx context.Context) View {
	ctx, cancel := context.WithTimeout(ctx, askTime)
	defer cancel()
	lines, code, err := control(ctx, service.Glance)
	switch {
	case errors.Is(err, winsvc.ErrNotRunning):
		return View{NotRunning: true}
	case err != nil:
		return View{Problem: Failure([]string{err.Error()}, 1)}
	case code != 0:
		return View{Problem: Failure(lines, code)}
	}
	var g glance.Glance
	if len(lines) == 0 || json.Unmarshal([]byte(lines[len(lines)-1]), &g) != nil || g.State == "" {
		return View{Problem: "The service answered in a way that cannot be read."}
	}
	return View{Glance: &g}
}

// control gives the service a command over its pipe, and returns what it
// printed and its exit status.
func control(ctx context.Context, command string) ([]string, int, error) {
	var out bytes.Buffer
	code, err := winsvc.ControlReport(ctx, wsl.NewReport(service.KindControl).Set("Command", command), &out)
	if err != nil {
		return nil, code, err
	}
	return strings.Split(strings.TrimRight(out.String(), "\n"), "\n"), code, nil
}

func shellExecute(verb, file, args string) error {
	v, err := windows.UTF16PtrFromString(verb)
	if err != nil {
		return err
	}
	f, err := windows.UTF16PtrFromString(file)
	if err != nil {
		return err
	}
	var p *uint16
	if args != "" {
		if p, err = windows.UTF16PtrFromString(args); err != nil {
			return err
		}
	}
	return windows.ShellExecute(0, v, f, p, nil, swShowNormal)
}

// message shows text in a message box.
func message(owner uintptr, text string) {
	t, err := windows.UTF16PtrFromString(text)
	if err != nil {
		return
	}
	c, err := windows.UTF16PtrFromString(caption)
	if err != nil {
		return
	}
	_, _ = windows.MessageBox(windows.HWND(owner), t, c, mbIconWarning|mbSetForegrnd)
}
