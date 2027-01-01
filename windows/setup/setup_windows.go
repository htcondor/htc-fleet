//go:build windows

package setup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/htcondor/htc-fleet/installer"
	"github.com/htcondor/htc-fleet/windows/winsvc"
	"github.com/htcondor/htc-fleet/windows/wsl"
)

var (
	procGetConsoleWindow      = kernel32.NewProc("GetConsoleWindow")
	procGetConsoleProcessList = kernel32.NewProc("GetConsoleProcessList")
	procFreeConsole           = kernel32.NewProc("FreeConsole")
	procAllocConsole          = kernel32.NewProc("AllocConsole")
	procSetForegroundWindow   = user32.NewProc("SetForegroundWindow")
	procBringWindowToTop      = user32.NewProc("BringWindowToTop")
	procAttachThreadInput     = user32.NewProc("AttachThreadInput")
	procShowWindow            = user32.NewProc("ShowWindow")
	procIsIconic              = user32.NewProc("IsIconic")
)

// displayFull is the setup program's WixBundleUILevel when it shows its
// window and a person may answer.
const displayFull = 4

// restartCode is what prepare exits with when Windows must restart first.
const restartCode = 3010

// Prepare is "htc-wsl prepare [-service URL] [-log FILE] [-ui LEVEL]", which
// the setup program runs as an administrator before it installs the MSI. It
// checks the fleet's address, or that the PC already has one, then runs
// install.ps1's checks and steps for Windows and WSL. It returns 0 when WSL is
// ready, 3010 when Windows must restart first, and 1 when it cannot go on;
// with the setup program's window up, a message then says why.
func Prepare(args []string) int {
	fs := flag.NewFlagSet("htc-wsl prepare", flag.ContinueOnError)
	service := fs.String("service", "", "the fleet's address")
	logFile := fs.String("log", "", "where to write what it does")
	ui := fs.Int("ui", 0, "the setup program's display level")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "htc-wsl prepare takes -service URL, -log FILE and -ui LEVEL: %q\n", args)
		return 1
	}
	var out io.Writer = os.Stdout
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			defer func() { _ = f.Close() }()
			out = io.MultiWriter(os.Stdout, f)
		}
	}
	if *ui == displayFull {
		raiseSetup()
	}
	fail := func(why string) int {
		_, _ = fmt.Fprintln(out, "htc-fleet: "+why)
		if *ui == displayFull {
			messageBox("HTC Fleet cannot be installed: " + why)
		}
		return 1
	}
	if *service != "" {
		if _, err := CheckService(*service); err != nil {
			return fail(err.Error())
		}
	} else if !setUp() {
		return fail(ErrNoService.Error())
	}
	code, last, err := powerShell(installer.PrepareScript(), out)
	switch {
	case err != nil:
		return fail(err.Error())
	case code == 0 || code == restartCode:
		return code
	}
	why := strings.TrimPrefix(last, "htc-fleet: ")
	if why == "" {
		why = fmt.Sprintf("the checks of Windows and WSL failed with %d", code)
	}
	if *ui == displayFull {
		messageBox("HTC Fleet cannot be installed: " + why)
	}
	return 1
}

// raiseSetup brings the setup program's window to the front. After Windows
// asks for an administrator, the window that had the focus before is often in
// front of it.
func raiseSetup() {
	hwnd := setupWindow()
	if hwnd == 0 {
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// Windows lets a thread that shares the foreground thread's input take
	// the foreground.
	if fg := windows.GetForegroundWindow(); fg != 0 && fg != hwnd {
		if tid, err := windows.GetWindowThreadProcessId(fg, nil); err == nil && tid != 0 {
			me := windows.GetCurrentThreadId()
			if r, _, _ := procAttachThreadInput.Call(uintptr(me), uintptr(tid), 1); r != 0 {
				defer func() { _, _, _ = procAttachThreadInput.Call(uintptr(me), uintptr(tid), 0) }()
			}
		}
	}
	if r, _, _ := procIsIconic.Call(uintptr(hwnd)); r != 0 {
		_, _, _ = procShowWindow.Call(uintptr(hwnd), windows.SW_RESTORE)
	}
	_, _, _ = procBringWindowToTop.Call(uintptr(hwnd))
	_, _, _ = procSetForegroundWindow.Call(uintptr(hwnd))
}

// setupWindow returns the setup program's window: the window of WiX's
// bootstrapper application in a process above prepare, which the setup
// program's elevated process runs.
func setupWindow() windows.HWND {
	up := ancestors(uint32(os.Getpid()), parents(), 4) //nolint:gosec // a process ID
	if len(up) == 0 {
		return 0
	}
	var found windows.HWND
	each := syscall.NewCallback(func(h windows.HWND, _ uintptr) uintptr {
		var pid uint32
		if _, err := windows.GetWindowThreadProcessId(h, &pid); err != nil || !slices.Contains(up, pid) || !windows.IsWindowVisible(h) {
			return 1
		}
		var class [64]uint16
		if n, err := windows.GetClassName(h, &class[0], int32(len(class))); err != nil || windows.UTF16ToString(class[:n]) != "WixStdBA" {
			return 1
		}
		found = h
		return 0
	})
	_ = windows.EnumWindows(each, nil) // an error when it stops early
	return found
}

// parents maps each process to its parent.
func parents() map[uint32]uint32 {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	m := map[uint32]uint32{}
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err := windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		m[e.ProcessID] = e.ParentProcessID
	}
	return m
}

// setUp reports whether the installer has set this PC up for a fleet.
func setUp() bool {
	p, err := winsvc.DefaultPaths()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(p.ConfDir, winsvc.InstallConf))
	return err == nil
}

// powerShell runs a script, which it reads from its standard input, and
// returns its exit code and the last line that it printed.
func powerShell(script string, out io.Writer) (int, string, error) {
	ps := filepath.Join(os.Getenv("SystemRoot"), `System32\WindowsPowerShell\v1.0\powershell.exe`)
	cmd := exec.CommandContext(context.Background(), ps, //nolint:gosec // Windows' own PowerShell
		"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-Command", "& ([scriptblock]::Create([Console]::In.ReadToEnd()))")
	cmd.Stdin = strings.NewReader(script)
	// A console of its own, without a window: htc-wsl may have none.
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	lines := &lastLine{w: out}
	cmd.Stdout, cmd.Stderr = lines, lines
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), lines.last(), nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("PowerShell: %w", err)
	}
	return 0, lines.last(), nil
}

// lastLine passes on what it is given, and keeps the last line that is not
// empty.
type lastLine struct {
	mu   sync.Mutex
	w    io.Writer
	text string
	line string
}

func (l *lastLine) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text += string(b)
	for {
		i := strings.IndexByte(l.text, '\n')
		if i < 0 {
			break
		}
		if s := strings.TrimSpace(l.text[:i]); s != "" {
			l.line = s
		}
		l.text = l.text[i+1:]
	}
	return l.w.Write(b)
}

func (l *lastLine) last() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := strings.TrimSpace(l.text); s != "" {
		return s
	}
	return l.line
}

func messageBox(text string) {
	t, err := windows.UTF16PtrFromString(text)
	if err != nil {
		return
	}
	c, _ := windows.UTF16PtrFromString("HTC Fleet Setup")
	_, _ = windows.MessageBox(0, t, c, windows.MB_OK|windows.MB_ICONERROR|windows.MB_SETFOREGROUND|windows.MB_TOPMOST)
}

// Connect is "htc-wsl connect [-window]": it waits for the distribution as
// install.ps1 does, and if the PC is not enrolled, starts enrolling it and
// opens the page where the person at the screen enters the code. It writes
// what happens as text; with -window, which the setup program gives when it
// runs it at its end as an administrator, or with nowhere to write, it shows
// a window instead.
func Connect(args []string) int {
	fs := flag.NewFlagSet("htc-wsl connect", flag.ContinueOnError)
	window := fs.Bool("window", false, "show a window rather than text")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return 2
	}
	if *window || !canWrite() {
		return connectWindow()
	}
	defer pause()
	return connect(context.Background(), &textUI{})
}

// connectUI is what connect tells as it goes.
type connectUI interface {
	fleet(fleetd string)
	say(line string)            // about the wait
	step(doing, problem string) // after each look at the distribution
	line(line string)           // of "htc-wsl enroll"
	failed(why string, details []string)
	connected()                // it was already
	ended(code int, err error) // how "htc-wsl enroll" ended
}

func connect(ctx context.Context, ui connectUI) int {
	p, err := winsvc.DefaultPaths()
	if err != nil {
		ui.failed(err.Error(), nil)
		return 1
	}
	fleetd := ""
	if s, err := wsl.Load(p.Places()); err == nil {
		fleetd = s.URL
	}
	ui.fleet(fleetd)
	ui.say("Waiting for the distribution to start. The first time takes a few minutes.")
	status := func(ctx context.Context) (string, int) {
		var b bytes.Buffer
		code, err := winsvc.ControlContext(ctx, "status", &b)
		if err != nil {
			return b.String(), 1
		}
		return b.String(), code
	}
	w := NewWaiter(status, ui.say, ui.say)
	w.Step = ui.step
	text, err := w.Wait(ctx)
	if err != nil {
		details := []string{"What htc-wsl says:"}
		for _, l := range Report(text) {
			details = append(details, "  "+l)
		}
		details = append(details, "", "The end of its log, "+p.Log+":")
		for _, l := range tail(p.Log, 20) {
			details = append(details, "  "+l)
		}
		ui.failed(err.Error(), details)
		return 1
	}
	if Enrolled(text) {
		ui.connected()
		return 0
	}
	lw := &lineWriter{line: ui.line}
	code, err := winsvc.ControlContext(ctx, "enroll", lw)
	lw.flush()
	ui.ended(code, err)
	if err != nil {
		return 1
	}
	return code
}

// textUI writes what happens, in a console.
type textUI struct {
	fleetd string
	opened bool
}

func (t *textUI) fleet(fleetd string) { t.fleetd = fleetd }
func (t *textUI) say(l string)        { fmt.Println(l) }
func (t *textUI) step(string, string) {}
func (t *textUI) connected()          { t.say("This PC is connected to its fleet.") }

func (t *textUI) line(l string) {
	t.say(l)
	if a, ok := Address(l, t.fleetd); ok && !t.opened {
		t.opened = true
		go func() {
			if err := openBrowser(a); err != nil {
				t.say("The browser did not open: " + err.Error())
			}
		}()
	}
}

func (t *textUI) failed(why string, details []string) {
	if len(details) > 0 {
		t.say("")
		for _, l := range details {
			t.say(l)
		}
		t.say("")
	}
	t.say("htc-fleet: " + why)
	if t.fleetd != "" {
		t.say("For help, send what this window shows to the people who run " + t.fleetd + ".")
	}
}

func (t *textUI) ended(_ int, err error) {
	if err != nil {
		t.say("htc-fleet: " + err.Error())
	}
}

// viewUI tells a view, which a window shows.
type viewUI struct {
	v    *view
	open func(address string)
}

func (u *viewUI) fleet(fleetd string)           { u.v.setFleet(fleetd) }
func (u *viewUI) say(string)                    {}
func (u *viewUI) step(doing, problem string)    { u.v.step(doing, problem) }
func (u *viewUI) failed(why string, d []string) { u.v.failed(why, d) }
func (u *viewUI) connected()                    { u.v.connected() }
func (u *viewUI) ended(code int, err error)     { u.v.ended(code, err) }

func (u *viewUI) line(l string) {
	if a := u.v.line(l); a != "" {
		u.open(a)
	}
}

// connectWindow is "htc-wsl connect -window": connect, in a task dialog. A
// copy of htc-wsl.exe without its manifest has no task dialogs, and writes
// text in a console instead.
func connectWindow() int {
	detachConsole()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if procTaskDialogIndirect.Find() != nil {
		textConsole()
		defer pause()
		return connect(ctx, &textUI{})
	}
	v := newView("", time.Now())
	open := func(address string) {
		go func() {
			if err := openBrowser(address); err != nil {
				v.browserFailed(err)
			}
		}()
	}
	done := make(chan int, 1)
	go func() { done <- connect(ctx, &viewUI{v: v, open: open}) }()
	d := &dialog{v: v, open: open}
	if err := d.show(); err != nil {
		messageBox("HTC Fleet cannot show its window: " + err.Error())
		return 1
	}
	// Closed before the end, it stops enrolling.
	cancel()
	select {
	case code := <-done:
		return code
	case <-time.After(5 * time.Second):
		return 1
	}
}

// canWrite reports whether text has anywhere to go: a console, or a standard
// output that the process was given.
func canWrite() bool {
	if h, _, _ := procGetConsoleWindow.Call(); h != 0 {
		return true
	}
	h, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE)
	return err == nil && h != 0
}

// detachConsole lets go of a console that Windows made for this process
// alone: before Windows 11 24H2, Windows makes one despite the manifest.
func detachConsole() {
	if h, _, _ := procGetConsoleWindow.Call(); h == 0 {
		return
	}
	var pids [2]uint32
	if n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids))); n != 1 {
		return // a terminal's
	}
	_, _, _ = procFreeConsole.Call()
	for _, f := range []struct {
		file **os.File
		flag int
	}{{&os.Stdin, os.O_RDONLY}, {&os.Stdout, os.O_WRONLY}, {&os.Stderr, os.O_WRONLY}} {
		if nul, err := os.OpenFile(os.DevNull, f.flag, 0); err == nil {
			*f.file = nul
		}
	}
}

// textConsole gives the process a console to write to, if it has none.
func textConsole() {
	if h, _, _ := procGetConsoleWindow.Call(); h != 0 {
		return
	}
	if r, _, _ := procAllocConsole.Call(); r == 0 {
		return
	}
	if in, err := os.OpenFile("CONIN$", os.O_RDWR, 0); err == nil {
		os.Stdin = in
	}
	if out, err := os.OpenFile("CONOUT$", os.O_RDWR, 0); err == nil {
		os.Stdout, os.Stderr = out, out
	}
}

// pause keeps the window open until the person has read it.
func pause() {
	var mode uint32
	if windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode) != nil {
		return
	}
	fmt.Println()
	fmt.Print("Press Enter to close this window.")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

// tail returns the last n lines of a file.
func tail(path string, n int) []string {
	data, err := os.ReadFile(path) //nolint:gosec // htc-wsl's own log
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(data), "\r\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, "\r")
	}
	return lines
}

// lineWriter calls line for each line written to it.
type lineWriter struct {
	line func(string)
	rest string
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.rest += string(b)
	for {
		i := strings.IndexByte(w.rest, '\n')
		if i < 0 {
			return len(b), nil
		}
		w.line(strings.TrimRight(w.rest[:i], "\r"))
		w.rest = w.rest[i+1:]
	}
}

func (w *lineWriter) flush() {
	if w.rest != "" {
		w.line(w.rest)
		w.rest = ""
	}
}
