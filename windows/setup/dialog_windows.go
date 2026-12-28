//go:build windows

package setup

import (
	"fmt"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	comctl32                         = windows.NewLazySystemDLL("comctl32.dll")
	procTaskDialogIndirect           = comctl32.NewProc("TaskDialogIndirect")
	procInitCommonControlsEx         = comctl32.NewProc("InitCommonControlsEx")
	user32                           = windows.NewLazySystemDLL("user32.dll")
	procSendMessageW                 = user32.NewProc("SendMessageW")
	procSetThreadDpiAwarenessContext = user32.NewProc("SetThreadDpiAwarenessContext")
	procOpenClipboard                = user32.NewProc("OpenClipboard")
	procCloseClipboard               = user32.NewProc("CloseClipboard")
	procEmptyClipboard               = user32.NewProc("EmptyClipboard")
	procSetClipboardData             = user32.NewProc("SetClipboardData")
	kernel32                         = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalAlloc                  = kernel32.NewProc("GlobalAlloc")
	procGlobalLock                   = kernel32.NewProc("GlobalLock")
	procGlobalUnlock                 = kernel32.NewProc("GlobalUnlock")
	procGlobalFree                   = kernel32.NewProc("GlobalFree")
	procRtlMoveMemory                = kernel32.NewProc("RtlMoveMemory")
)

// From commctrl.h.
const (
	tdfAllowDialogCancellation = 0x0008
	tdfUseCommandLinks         = 0x0010
	tdfShowMarqueeProgressBar  = 0x0400
	tdfCallbackTimer           = 0x0800
	tdfCanBeMinimized          = 0x8000

	tdcbfCancel = 0x0008
	tdcbfClose  = 0x0020

	tdnCreated       = 0
	tdnNavigated     = 1
	tdnButtonClicked = 2
	tdnTimer         = 4
	tdnDestroyed     = 5

	wmUser                   = 0x0400
	tdmNavigatePage          = wmUser + 101
	tdmSetProgressBarMarquee = wmUser + 107
	tdmSetElementText        = wmUser + 108
	tdeContent               = 0
	tdeFooter                = 2
	tdeMainInstruction       = 3
	tdErrorIcon              = 0xfffe // MAKEINTRESOURCEW(-2)
	tdInformationIcon        = 0xfffd // MAKEINTRESOURCEW(-3)
	sFalse                   = 1
	dpiPerMonitorAwareV2     = ^uintptr(3) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2, (HANDLE)-4
	iccStandardClasses       = 0x4000
	iccProgressClass         = 0x0020
	cfUnicodeText            = 13
	gmemMoveable             = 0x0002
	buttonOpen               = 100
	buttonCopy               = 101
	dialogTitle              = "HTC Fleet"
)

// dialog shows a view in a task dialog until the person closes it.
type dialog struct {
	v     *view
	open  func(address string)
	hwnd  uintptr
	shown page
	keep  [][]byte // what the pages point to, for as long as the dialog lasts
}

var (
	// current is the dialog that the callback serves: one at a time.
	current *dialog
	// callback is taskDialogCallback for Windows, made once.
	callback     uintptr
	callbackOnce sync.Once
)

// show shows the dialog until the person closes it.
func (d *dialog) show() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err == nil {
		defer windows.CoUninitialize()
	}
	if procSetThreadDpiAwarenessContext.Find() == nil {
		_, _, _ = procSetThreadDpiAwarenessContext.Call(dpiPerMonitorAwareV2)
	}
	icc := struct{ size, classes uint32 }{8, iccStandardClasses | iccProgressClass}
	_, _, _ = procInitCommonControlsEx.Call(uintptr(unsafe.Pointer(&icc)))

	callbackOnce.Do(func() { callback = windows.NewCallback(taskDialogCallback) })
	current = d
	defer func() { current = nil }()
	d.shown = d.v.page(time.Now())
	cfg := d.config(d.shown)
	hr, _, _ := procTaskDialogIndirect.Call(uintptr(unsafe.Pointer(&cfg[0])), 0, 0, 0)
	runtime.KeepAlive(d.keep)
	if int32(hr) < 0 { //nolint:gosec // an HRESULT
		return fmt.Errorf("TaskDialogIndirect: HRESULT %#x", uint32(hr)) //nolint:gosec // an HRESULT
	}
	return nil
}

// utf16 returns s for Windows, kept for as long as the dialog lasts, or 0
// for "".
func (d *dialog) utf16(s string) uintptr {
	if s == "" {
		return 0
	}
	return d.text(s)
}

// text returns s for Windows, kept for as long as the dialog lasts.
func (d *dialog) text(s string) uintptr {
	u, err := windows.UTF16FromString(s)
	if err != nil {
		u, _ = windows.UTF16FromString("?")
	}
	b := unsafe.Slice((*byte)(unsafe.Pointer(&u[0])), 2*len(u))
	d.keep = append(d.keep, b)
	return uintptr(unsafe.Pointer(&b[0]))
}

// config returns a TASKDIALOGCONFIG for p.
func (d *dialog) config(p page) []byte {
	c := taskDialogConfig{
		flags:       tdfAllowDialogCancellation | tdfCallbackTimer | tdfCanBeMinimized,
		title:       d.utf16(dialogTitle),
		instruction: d.utf16(p.instruction),
		content:     d.utf16(p.content),
		footer:      d.utf16(p.footer),
		callback:    callback,
	}
	var ids []int32
	var texts []uintptr
	switch p.stage {
	case stageWaiting, stageCode:
		c.commonButtons = tdcbfCancel
	default:
		c.commonButtons = tdcbfClose
	}
	switch p.stage {
	case stageConnected:
		c.mainIcon = tdInformationIcon
	case stageFailed:
		c.mainIcon = tdErrorIcon
	}
	if p.progress {
		c.flags |= tdfShowMarqueeProgressBar
	}
	if p.open {
		c.flags |= tdfUseCommandLinks
		ids = append(ids, buttonOpen)
		texts = append(texts, d.utf16("Open the fleet's page\n"+d.v.addressNow()))
		c.defaultButton = buttonOpen
	}
	if p.copyDetails {
		ids = append(ids, buttonCopy)
		texts = append(texts, d.utf16("Copy details"))
		c.expandedInformation = d.utf16(p.details)
		c.collapsedControlText = d.utf16("Show details")
		c.expandedControlText = d.utf16("Hide details")
	}
	if len(ids) > 0 {
		b := taskDialogButtons(ids, texts)
		d.keep = append(d.keep, b)
		c.numButtons = uint32(len(ids)) //nolint:gosec // two at most
		c.buttons = uintptr(unsafe.Pointer(&b[0]))
	}
	b := c.bytes()
	d.keep = append(d.keep, b)
	return b
}

func (d *dialog) send(msg, wparam, lparam uintptr) {
	_, _, _ = procSendMessageW.Call(d.hwnd, msg, wparam, lparam)
}

// tick shows what has changed since the last tick.
func (d *dialog) tick() {
	p := d.v.page(time.Now())
	old := d.shown
	if p.stage != old.stage || p.open != old.open || p.copyDetails != old.copyDetails || p.progress != old.progress {
		d.shown = p
		cfg := d.config(p)
		d.send(tdmNavigatePage, 0, uintptr(unsafe.Pointer(&cfg[0])))
		return
	}
	d.shown = p
	for _, e := range []struct {
		element  uintptr
		now, was string
	}{
		{tdeMainInstruction, p.instruction, old.instruction},
		{tdeContent, p.content, old.content},
		{tdeFooter, p.footer, old.footer},
	} {
		if e.now != e.was {
			d.send(tdmSetElementText, e.element, d.text(e.now))
		}
	}
}

// taskDialogCallback is the dialog's PFTASKDIALOGCALLBACK.
func taskDialogCallback(hwnd, msg, wparam, _, _ uintptr) uintptr {
	d := current
	if d == nil {
		return 0
	}
	d.hwnd = hwnd
	switch msg {
	case tdnCreated, tdnNavigated:
		if d.shown.progress {
			d.send(tdmSetProgressBarMarquee, 1, 0)
		}
	case tdnTimer:
		d.tick()
	case tdnButtonClicked:
		switch wparam {
		case buttonOpen:
			if a := d.v.addressNow(); a != "" {
				d.open(a)
			}
			return sFalse
		case buttonCopy:
			_ = copyText(hwnd, d.shown.text())
			return sFalse
		}
	case tdnDestroyed:
		d.hwnd = 0
	}
	return 0
}

// copyText puts text on the clipboard.
func copyText(hwnd uintptr, text string) error {
	u, err := windows.UTF16FromString(windowsLines(text))
	if err != nil {
		return err
	}
	if r, _, err := procOpenClipboard.Call(hwnd); r == 0 {
		return fmt.Errorf("OpenClipboard: %w", err)
	}
	defer func() { _, _, _ = procCloseClipboard.Call() }()
	_, _, _ = procEmptyClipboard.Call()
	size := uintptr(2 * len(u))
	h, _, err := procGlobalAlloc.Call(gmemMoveable, size)
	if h == 0 {
		return fmt.Errorf("GlobalAlloc: %w", err)
	}
	p, _, err := procGlobalLock.Call(h)
	if p == 0 {
		_, _, _ = procGlobalFree.Call(h)
		return fmt.Errorf("GlobalLock: %w", err)
	}
	_, _, _ = procRtlMoveMemory.Call(p, uintptr(unsafe.Pointer(&u[0])), size)
	_, _, _ = procGlobalUnlock.Call(h)
	if r, _, err := procSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		_, _, _ = procGlobalFree.Call(h)
		return fmt.Errorf("SetClipboardData: %w", err)
	}
	return nil
}
