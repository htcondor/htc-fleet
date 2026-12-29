//go:build windows

package setup

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ole32                       = windows.NewLazySystemDLL("ole32.dll")
	procCoCreateInstance        = ole32.NewProc("CoCreateInstance")
	oleaut32                    = windows.NewLazySystemDLL("oleaut32.dll")
	procSysAllocString          = oleaut32.NewProc("SysAllocString")
	procVariantClear            = oleaut32.NewProc("VariantClear")
	procGetShellWindow          = user32.NewProc("GetShellWindow")
	advapi32                    = windows.NewLazySystemDLL("advapi32.dll")
	procCreateProcessWithTokenW = advapi32.NewProc("CreateProcessWithTokenW")
)

var (
	clsidShellWindows   = mustGUID("{9BA05972-F6A8-11CF-A442-00A0C90A8F39}")
	iidIShellWindows    = mustGUID("{85CB6900-4D95-11CF-960C-0080C7F4EE85}")
	iidIServiceProvider = mustGUID("{6D5140C1-7436-11CE-8034-00AA006009FA}")
	sidSTopLevelBrowser = mustGUID("{4C96BE40-915C-11CF-99D3-00AA004AE837}")
	iidIShellBrowser    = mustGUID("{000214E2-0000-0000-C000-000000000046}")
	iidIDispatch        = mustGUID("{00020400-0000-0000-C000-000000000046}")
	iidNull             windows.GUID
)

const (
	clsctxServer             = 0x1 | 0x4 // CLSCTX_INPROC_SERVER | CLSCTX_LOCAL_SERVER
	swcDesktop               = 8         // SWC_DESKTOP
	swfoNeedDispatch         = 1         // SWFO_NEEDDISPATCH
	svgioBackground          = 0         // SVGIO_BACKGROUND
	localeUserDefault        = 0x0400
	dispatchMethod           = 1
	dispatchPropertyGet      = 2
	vtI4                     = 3
	vtBSTR                   = 8
	vtDispatch               = 9
	swShowNormal             = 1
	createUnicodeEnvironment = 0x00000400

	// Places in the vtables, after IUnknown's QueryInterface (0),
	// AddRef (1) and Release (2).
	methodQueryInterface       = 0
	methodRelease              = 2
	methodGetIDsOfNames        = 5  // IDispatch
	methodInvoke               = 6  // IDispatch
	methodQueryService         = 3  // IServiceProvider
	methodFindWindowSW         = 15 // IShellWindows
	methodQueryActiveShellView = 15 // IShellBrowser
	methodGetItemObject        = 15 // IShellView
)

// coInitialize makes the thread a single-threaded apartment. Each success,
// S_FALSE among them, needs a CoUninitialize.
func coInitialize() error {
	err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED)
	if errors.Is(err, syscall.Errno(1)) { // S_FALSE: it was already
		return nil
	}
	return err
}

func mustGUID(s string) windows.GUID {
	g, err := windows.GUIDFromString(s)
	if err != nil {
		panic(err)
	}
	return g
}

// openBrowser opens a fleet's https address in the default browser of the
// person at the screen, never as an administrator: elevated, it asks the
// desktop's Explorer to open it, or else starts it with the token of the
// session's shell.
func openBrowser(address string) error {
	if err := browsable(address); err != nil {
		return err
	}
	if !windows.GetCurrentProcessToken().IsElevated() {
		return shellExecute(address)
	}
	errs := []error{}
	for _, open := range []func(string) error{desktopShellExecute, shellTokenOpen} {
		err := open(address)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func shellExecute(address string) error {
	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	file, err := windows.UTF16PtrFromString(address)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, verb, file, nil, nil, swShowNormal)
}

// comObject is a COM interface pointer.
type comObject struct{ vtbl *[32]uintptr }

// call calls the method in the slot, with the object first. Like
// syscall.SyscallN, it moves what its arguments point to off the stack, for
// as long as the call lasts.
//
//go:uintptrescapes
func (o *comObject) call(method int, args ...uintptr) int32 {
	r, _, _ := syscall.SyscallN(o.vtbl[method], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return int32(r) //nolint:gosec // an HRESULT
}

func (o *comObject) release() {
	if o != nil {
		o.call(methodRelease)
	}
}

func comFailed(what string, hr int32, o *comObject) error {
	switch {
	case hr < 0:
		return fmt.Errorf("%s: HRESULT %#x", what, uint32(hr)) //nolint:gosec // an HRESULT
	case o == nil:
		return fmt.Errorf("%s: none", what)
	}
	return nil
}

// variant is a VARIANT on 64-bit Windows.
type variant struct {
	vt  uint16
	_   [3]uint16
	val [2]uint64
}

func (v *variant) dispatch() *comObject {
	if v.vt != vtDispatch {
		return nil
	}
	return *(**comObject)(unsafe.Pointer(&v.val[0]))
}

func (v *variant) clear() { _, _, _ = procVariantClear.Call(uintptr(unsafe.Pointer(v))) }

func bstr(s string) (*variant, error) {
	u, err := windows.UTF16PtrFromString(s)
	if err != nil {
		return nil, err
	}
	b, _, _ := procSysAllocString.Call(uintptr(unsafe.Pointer(u)))
	if b == 0 {
		return nil, errors.New("SysAllocString failed")
	}
	v := &variant{vt: vtBSTR}
	v.val[0] = uint64(b)
	return v, nil
}

// desktopShellExecute has the desktop's Explorer open the address, as the
// person at the screen: IShellWindows finds the desktop's view, whose
// Shell.Application object runs ShellExecute in Explorer.
func desktopShellExecute(address string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := coInitialize(); err != nil {
		return fmt.Errorf("CoInitializeEx: %w", err)
	}
	defer windows.CoUninitialize()

	var windowsObj *comObject
	hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidShellWindows)), 0, clsctxServer,
		uintptr(unsafe.Pointer(&iidIShellWindows)), uintptr(unsafe.Pointer(&windowsObj)))
	if err := comFailed("ShellWindows", int32(hr), windowsObj); err != nil { //nolint:gosec // an HRESULT
		return err
	}
	defer windowsObj.release()

	loc := variant{vt: vtI4} // CSIDL_DESKTOP
	var root variant
	var hwnd int32
	var desktop *comObject
	r := windowsObj.call(methodFindWindowSW, uintptr(unsafe.Pointer(&loc)), uintptr(unsafe.Pointer(&root)),
		swcDesktop, uintptr(unsafe.Pointer(&hwnd)), swfoNeedDispatch, uintptr(unsafe.Pointer(&desktop)))
	if err := comFailed("the desktop's window", r, desktop); err != nil {
		return err
	}
	defer desktop.release()

	var services *comObject
	if err := comFailed("IServiceProvider", desktop.call(methodQueryInterface, uintptr(unsafe.Pointer(&iidIServiceProvider)),
		uintptr(unsafe.Pointer(&services))), services); err != nil {
		return err
	}
	defer services.release()
	var browser *comObject
	if err := comFailed("IShellBrowser", services.call(methodQueryService, uintptr(unsafe.Pointer(&sidSTopLevelBrowser)),
		uintptr(unsafe.Pointer(&iidIShellBrowser)), uintptr(unsafe.Pointer(&browser))), browser); err != nil {
		return err
	}
	defer browser.release()
	var view *comObject
	if err := comFailed("IShellView", browser.call(methodQueryActiveShellView, uintptr(unsafe.Pointer(&view))), view); err != nil {
		return err
	}
	defer view.release()
	var background *comObject
	if err := comFailed("the view's object", view.call(methodGetItemObject, svgioBackground,
		uintptr(unsafe.Pointer(&iidIDispatch)), uintptr(unsafe.Pointer(&background))), background); err != nil {
		return err
	}
	defer background.release()

	var app variant
	if err := invoke(background, "Application", dispatchPropertyGet, nil, &app); err != nil {
		return err
	}
	defer app.clear()
	shell := app.dispatch()
	if shell == nil {
		return errors.New("the view has no Shell.Application")
	}
	// ShellExecute(File, vArgs, vDir, vOperation, vShow), last first.
	args := make([]variant, 0, 5)
	defer func() {
		for i := range args {
			args[i].clear()
		}
	}()
	args = append(args, variant{vt: vtI4, val: [2]uint64{swShowNormal}})
	for _, s := range []string{"", "", "", address} {
		v, err := bstr(s)
		if err != nil {
			return err
		}
		args = append(args, *v)
	}
	var result variant
	defer result.clear()
	return invoke(shell, "ShellExecute", dispatchMethod, args, &result)
}

// invoke calls a method or reads a property through IDispatch.
func invoke(o *comObject, name string, flags uint16, args []variant, result *variant) error {
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	var id int32
	if hr := o.call(methodGetIDsOfNames, uintptr(unsafe.Pointer(&iidNull)), uintptr(unsafe.Pointer(&n)), 1,
		localeUserDefault, uintptr(unsafe.Pointer(&id))); hr < 0 {
		return fmt.Errorf("%s: HRESULT %#x", name, uint32(hr)) //nolint:gosec // an HRESULT
	}
	// DISPPARAMS. Its args is a pointer, so that the arguments move off the
	// stack with it.
	params := struct {
		args          *variant
		named         *int32
		nArgs, nNamed uint32
	}{}
	if len(args) > 0 {
		params.args, params.nArgs = &args[0], uint32(len(args)) //nolint:gosec // five at most
	}
	hr := o.call(methodInvoke, uintptr(id), uintptr(unsafe.Pointer(&iidNull)), localeUserDefault, uintptr(flags), //nolint:gosec // a DISPID
		uintptr(unsafe.Pointer(&params)), uintptr(unsafe.Pointer(result)), 0, 0)
	runtime.KeepAlive(args)
	if hr < 0 {
		return fmt.Errorf("%s: HRESULT %#x", name, uint32(hr)) //nolint:gosec // an HRESULT
	}
	return nil
}

// shellTokenOpen starts "rundll32 url.dll,FileProtocolHandler ADDRESS",
// which opens the default browser, with the token of the process that owns
// the desktop's shell window.
func shellTokenOpen(address string) error {
	hwnd, _, _ := procGetShellWindow.Call()
	if hwnd == 0 {
		return errors.New("no shell window")
	}
	var pid uint32
	if _, err := windows.GetWindowThreadProcessId(windows.HWND(hwnd), &pid); err != nil {
		return fmt.Errorf("the shell's process: %w", err)
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return fmt.Errorf("the shell's process: %w", err)
	}
	defer func() { _ = windows.CloseHandle(proc) }()
	var tok windows.Token
	if err := windows.OpenProcessToken(proc, windows.TOKEN_DUPLICATE, &tok); err != nil {
		return fmt.Errorf("the shell's token: %w", err)
	}
	defer func() { _ = tok.Close() }()
	var primary windows.Token
	if err := windows.DuplicateTokenEx(tok, windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE|windows.TOKEN_ASSIGN_PRIMARY|
		windows.TOKEN_ADJUST_DEFAULT|windows.TOKEN_ADJUST_SESSIONID, nil, windows.SecurityImpersonation,
		windows.TokenPrimary, &primary); err != nil {
		return fmt.Errorf("the shell's token: %w", err)
	}
	defer func() { _ = primary.Close() }()
	env, err := primary.Environ(false)
	if err != nil {
		return fmt.Errorf("the shell's environment: %w", err)
	}
	block, err := windows.UTF16FromString(strings.Join(env, "\x00") + "\x00")
	if err != nil {
		return err
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	app := filepath.Join(system, "rundll32.exe")
	app16, err := windows.UTF16PtrFromString(app)
	if err != nil {
		return err
	}
	cmd, err := windows.UTF16FromString(windows.EscapeArg(app) + " url.dll,FileProtocolHandler " + address)
	if err != nil {
		return err
	}
	si := windows.StartupInfo{Flags: windows.STARTF_USESHOWWINDOW, ShowWindow: swShowNormal}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	r, _, err := procCreateProcessWithTokenW.Call(uintptr(primary), 0, uintptr(unsafe.Pointer(app16)),
		uintptr(unsafe.Pointer(&cmd[0])), createUnicodeEnvironment, uintptr(unsafe.Pointer(&block[0])), 0,
		uintptr(unsafe.Pointer(&si)), uintptr(unsafe.Pointer(&pi)))
	if r == 0 {
		return fmt.Errorf("CreateProcessWithTokenW: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)
	_ = windows.CloseHandle(pi.Process)
	return nil
}
