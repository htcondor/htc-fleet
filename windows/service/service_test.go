package service

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/glance"
	"github.com/htcondor/htc-fleet/windows/distress"
	"github.com/htcondor/htc-fleet/windows/link"
	"github.com/htcondor/htc-fleet/windows/wsl"
)

// fake is Windows for the service, with the real link behind io.Pipes.
type fake struct {
	t      *testing.T
	places wsl.Places
	lp     link.Paths

	mu          sync.Mutex
	vmStale     bool
	linkErr     error
	links       int
	restarts    []bool
	stopped     bool // the distribution is stopped, so the next link starts a new boot
	awake       bool
	inputs      map[uint32]wsl.HelperReport
	current     *fakeConn
	ran         [][]string
	settingsN   int
	noZygote    bool          // htc-zygote is not installed, and cannot be
	block       chan struct{} // commands wait on it, or on the link ending
	cancelled   []string      // the commands that stopped before block let them go
	removed     []int         // for each Unregister, how many links had started by then
	linkUp      bool          // a link runs
	prepareErr  error         // what Prepare returns
	hold        chan struct{} // Prepare waits on it
	preparing   bool          // Prepare waits on hold
	restartErr  error         // what Restart returns
	vmShutdown  bool          // Restart shuts the virtual machine down, and says so
	holdStop    chan struct{} // Restart waits on it
	stopping    bool          // Restart waits on holdStop
	vmCurrent   int           // VMCurrent calls
	glanceFails bool          // htc-zygote glance fails
	glanceSays  string        // what htc-zygote glance prints, if not the default
	glanceHold  chan struct{} // htc-zygote glance waits on it
	upgrades    int           // UpgradeLink calls
	upgradeErr  error         // what UpgradeLink returns
	upgraded    bool          // UpgradeLink replaces the link
	upgradeAt   int           // how many links had started at the last UpgradeLink
	upgradeHold bool          // UpgradeLink waits for its context to end
	zygoteOld   bool          // htc-zygote has neither glance nor -screen
	statusJSON  string        // what htc-zygote status -json prints
	upgradeEnds []error       // why each UpgradeLink that waited ended
	owner       *wsl.Owner    // what Owner returns, if not the default
}

type fakeConn struct {
	io.Reader
	in   *io.PipeWriter
	done chan error
}

func (c *fakeConn) Write(p []byte) (int, error) { return c.in.Write(p) }
func (c *fakeConn) Close() error                { return c.in.Close() }
func (c *fakeConn) Wait() error                 { return <-c.done }

func newFake(t *testing.T, conf string) *fake {
	dir := t.TempDir()
	f := &fake{t: t, inputs: map[uint32]wsl.HelperReport{}}
	f.places = wsl.Places{Conf: filepath.Join(dir, "win", "htc-fleet.conf"), Dir: filepath.Join(dir, "win", "config.d")}
	f.lp = link.Paths{
		Run:       filepath.Join(dir, "run"),
		WSLConf:   filepath.Join(dir, "etc", "wsl.conf"),
		ZygoteDir: filepath.Join(dir, "etc", "htc-zygote", "config.d"),
		CA:        filepath.Join(dir, "etc", "htc-zygote", "windows-ca.pem"),
		Jobs:      filepath.Join(dir, "jobs"),
		Uptime:    filepath.Join(dir, "uptime"),
	}
	for _, d := range []string{f.places.Dir, filepath.Dir(f.lp.WSLConf), f.lp.Jobs} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, f.places.Conf, conf)
	write(t, f.lp.Uptime, "100.0 50.0\n")
	write(t, f.lp.WSLConf, wsl.DistroConf())
	return f
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *fake) Settings() (*wsl.Settings, error) {
	f.mu.Lock()
	f.settingsN++
	f.mu.Unlock()
	return wsl.Load(f.places)
}

func (f *fake) Prepare(_ context.Context, _ *wsl.Settings, step func(string)) (bool, error) {
	f.mu.Lock()
	hold := f.hold
	f.preparing = hold != nil
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.preparing = false
	if f.prepareErr != nil {
		step("importing the distribution")
		return false, f.prepareErr
	}
	return f.vmStale, nil
}

// Link starts the real link, as wsl.exe would. The link remembers the
// wsl.conf the distribution started with, once per boot.
func (f *fake) Link(ctx context.Context) (Conn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.linkErr != nil {
		return nil, f.linkErr
	}
	if f.stopped {
		if err := os.RemoveAll(f.lp.Run); err != nil {
			return nil, err
		}
		f.stopped = false
	}
	f.links++
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	l := link.New(f.lp, outW)
	l.Run = func(ctx context.Context, args []string, line func(string)) (int, error) {
		f.mu.Lock()
		f.ran = append(f.ran, args)
		block, noZygote := f.block, f.noZygote
		f.mu.Unlock()
		if noZygote && args[0] != "htc-zygote" {
			line("Docker does not answer")
			return 1, nil
		}
		if block != nil && args[0] == "htc-zygote" {
			select {
			case <-block:
			case <-ctx.Done():
				f.mu.Lock()
				f.cancelled = append(f.cancelled, strings.Join(args, " "))
				f.mu.Unlock()
				return -1, ctx.Err()
			}
		}
		f.mu.Lock()
		old, statusJSON := f.zygoteOld, f.statusJSON
		f.mu.Unlock()
		switch {
		case old && slices.Contains(args, "-screen"):
			line("flag provided but not defined: -screen")
			line("usage: htc-zygote COMMAND")
			line("htc-zygote: flag provided but not defined: -screen")
			return 1, nil
		case old && len(args) > 1 && args[1] == "glance":
			line("usage: htc-zygote COMMAND")
			line(`htc-zygote: there is no command "glance"`)
			return 1, nil
		case slices.Equal(args, []string{"htc-zygote", "status", "-json"}) && statusJSON != "":
			for l := range strings.SplitSeq(statusJSON, "\n") {
				line(l)
			}
			return 0, nil
		}
		if len(args) > 1 && args[1] == "glance" {
			f.mu.Lock()
			fail, says, hold := f.glanceFails, f.glanceSays, f.glanceHold
			f.mu.Unlock()
			if hold != nil {
				select {
				case <-hold:
				case <-ctx.Done():
					return -1, ctx.Err()
				}
			}
			if fail {
				line("htc-zygote: the agent is not running")
				return 1, nil
			}
			if says != "" {
				line(says)
				return 0, nil
			}
			// What it was asked goes back as the note.
			line(`{"service":"https://fleet.example.org","connected":true,"state":"lending","reason":"Ready for jobs.",` +
				`"machine_page":"https://fleet.example.org/machines/h1","note":"` + strings.Join(args, " ") + `"}`)
			return 0, nil
		}
		line("ran " + strings.Join(args, " "))
		if args[len(args)-1] == "enroll" {
			line("To try again: sudo htc-zygote enroll")
		}
		return 0, nil
	}
	if err := l.RememberBoot(); err != nil {
		return nil, err
	}
	c := &fakeConn{Reader: outR, in: inW, done: make(chan error, 1)}
	go func() {
		err := l.Serve(ctx, inR, 10*time.Millisecond)
		_ = outW.Close()
		_ = inR.Close()
		f.mu.Lock()
		f.linkUp = false
		f.mu.Unlock()
		c.done <- err
	}()
	go func() {
		<-ctx.Done()
		_ = inW.Close()
	}()
	f.current, f.linkUp = c, true
	return c, nil
}

// Restart stops the distribution, as wsl --terminate would. The link goes on
// as a wsl.exe does that has not noticed yet: it sends the state of the
// stopped distribution until the service closes it.
func (f *fake) Restart(_ context.Context, vm bool) (bool, error) {
	f.mu.Lock()
	hold := f.holdStop
	f.stopping = hold != nil
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopping = false
	f.restarts = append(f.restarts, vm)
	if f.restartErr != nil {
		return false, f.restartErr
	}
	f.stopped = true
	return vm && f.vmShutdown, nil
}

func (f *fake) VMCurrent() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vmStale = false
	f.vmCurrent++
	return nil
}

func (f *fake) Places() wsl.Places { return f.places }

func (f *fake) Owner(*wsl.Settings) wsl.Owner {
	f.mu.Lock()
	o := f.owner
	f.mu.Unlock()
	if o != nil {
		return *o
	}
	return wsl.Owner{IdleSeconds: 600, Load: 0.25, Sessions: 1, GPU: wsl.GPU{OK: true, Lent: true, Measured: true,
		IdleSeconds: 1834, TotalMemoryMB: 12288, Load: 0.07, LoadPeak: 0.31, Engine: "3D", MemoryMB: 612}}
}

func (f *fake) Input(session uint32, r wsl.HelperReport) {
	f.mu.Lock()
	f.inputs[session] = r
	f.mu.Unlock()
}

func (f *fake) Host() (wsl.Host, error) {
	return wsl.HostFrom([]wsl.Route{{Prefix: netip.MustParsePrefix("0.0.0.0/0"), NextHop: netip.MustParseAddr("10.0.0.1"),
		Hardware: true, Up: true}}, []netip.Addr{netip.MustParseAddr("10.0.0.5")}, "nat"), nil
}

func (f *fake) Machine() wsl.Machine { return wsl.Machine{Hostname: "PC-1", Serial: "S123"} }

func (f *fake) KeepAwake(on bool) {
	f.mu.Lock()
	f.awake = on
	f.mu.Unlock()
}

func (f *fake) Logs() ([]string, error) { return []string{"a log line"}, nil }

func (f *fake) Unregister(_ context.Context, line func(string)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.linkUp {
		return errors.New("the link runs")
	}
	f.removed = append(f.removed, f.links)
	line("unregistered")
	return nil
}

func (f *fake) UpgradeLink(ctx context.Context) (bool, error) {
	f.mu.Lock()
	f.upgrades++
	f.upgradeAt = f.links
	hold := f.upgradeHold
	f.mu.Unlock()
	if hold {
		<-ctx.Done()
		f.mu.Lock()
		f.upgradeEnds = append(f.upgradeEnds, ctx.Err())
		f.mu.Unlock()
		return false, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.upgraded, f.upgradeErr
}

func (f *fake) get(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// eventually waits for cond, failing after a while.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func fileHas(path, text string) func() bool {
	return func() bool {
		data, err := os.ReadFile(path) //nolint:gosec // a test's file
		return err == nil && strings.Contains(string(data), text)
	}
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func start(t *testing.T, f *fake) (*Service, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	s := New(f, log.New(logs, "", 0))
	run(t, s)
	return s, logs
}

// run runs s, with short times, until the test ends.
func run(t *testing.T, s *Service) {
	t.Helper()
	s.Timing = Timing{Report: 10 * time.Millisecond, Reload: 20 * time.Millisecond, Backoff: time.Millisecond,
		MaxBackoff: 5 * time.Millisecond, Steady: time.Hour, Silent: time.Hour, DistressAt: time.Hour, DistressGap: time.Hour,
		Busy: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

const baseConf = "FLEETD_URL = https://fleet.example.org\nFLEET_POOL = pool.example.org\n"

// The link gets the machine, htc-zygote's files, the owner and the host.
func TestServiceReports(t *testing.T) {
	f := newFake(t, baseConf)
	_, logs := start(t, f)
	eventually(t, "the machine", fileHas(filepath.Join(f.lp.Run, "machine"), "Serial = S123"))
	eventually(t, "the owner", fileHas(filepath.Join(f.lp.Run, "owner"), "OwnerIdleSeconds = 600"))
	eventually(t, "the host", fileHas(filepath.Join(f.lp.Run, "host"), "HostAddresses = 10.0.0.5"))
	eventually(t, "htc-zygote's settings",
		fileHas(filepath.Join(f.lp.ZygoteDir, "20-windows-00-htc-fleet.conf"), "FLEET_POOL = pool.example.org"))
	eventually(t, "the owner logged", func() bool { return strings.Contains(logs.String(), "the owner is away") })

	// A new file in config.d reaches htc-zygote.
	write(t, filepath.Join(f.places.Dir, "50-site.conf"), "FLEET_EXTRA = 1\n")
	eventually(t, "the new file", fileHas(filepath.Join(f.lp.ZygoteDir, "20-windows-10-50-site.conf"), "FLEET_EXTRA = 1"))
	eventually(t, "htc-zygote reloaded", func() bool {
		found := false
		f.get(func() {
			for _, r := range f.ran {
				if strings.Join(r, " ") == "systemctl reload-or-restart htc-zygote.service" {
					found = true
				}
			}
		})
		return found
	})

	// Its log reaches the distribution.
	eventually(t, "the log in the distribution", fileHas(filepath.Join(f.lp.Run, "log"), "the owner is away"))
	f.get(func() {
		if f.links != 1 {
			t.Errorf("the link started %d times", f.links)
		}
	})
}

// A line logged by any part of htc-wsl, with the logger alone, goes to the
// log it was given and to the distribution's log, with the time and the
// prefix only in the first.
func TestServiceLogReachesLink(t *testing.T) {
	f := newFake(t, baseConf)
	logs := &logBuffer{}
	s := New(f, log.New(logs, "htc-wsl: ", log.LUTC|log.Ldate))
	run(t, s)
	eventually(t, "the state", statusHas(s, "Jobs running: 0"))
	s.Log.Printf("wsl.exe: %s", "a line from Windows")
	logFile := filepath.Join(f.lp.Run, "log")
	eventually(t, "the line in the distribution", fileHas(logFile, "wsl.exe: a line from Windows"))
	if data, _ := os.ReadFile(logFile); !slices.Contains(strings.Split(string(data), "\n"), "wsl.exe: a line from Windows") { //nolint:gosec // a test's file
		t.Errorf("the distribution's log:\n%s", data)
	}
	day := time.Now().UTC().Format("2006/01/02")
	if !strings.Contains(logs.String(), "htc-wsl: "+day+" wsl.exe: a line from Windows\n") {
		t.Errorf("log:\n%s", logs)
	}
}

// Lines logged while the link does not run wait for it, the last
// maxBacklog of them, and follow once it runs.
func TestServiceLogBacklog(t *testing.T) {
	f := newFake(t, baseConf)
	logs := &logBuffer{}
	s := New(f, log.New(logs, "", 0))
	for i := range maxBacklog + 10 {
		s.Log.Printf("early %03d", i)
	}
	s.mu.Lock()
	n, first := len(s.backlog), s.backlog[0]
	s.mu.Unlock()
	if n != maxBacklog || !strings.HasSuffix(first, " early 010") {
		t.Errorf("%d lines wait, the first %q", n, first)
	}
	if !strings.Contains(logs.String(), "early 000\n") || !strings.Contains(logs.String(), "early 209\n") {
		t.Errorf("log:\n%s", logs)
	}
	run(t, s)
	// Lines logged once the link runs follow the backlog.
	eventually(t, "the link", statusHas(s, "Distribution: running"))
	s.Log.Printf("late")
	logFile := filepath.Join(f.lp.Run, "log")
	eventually(t, "the lines in the distribution", fileHas(logFile, "late\n"))
	data, _ := os.ReadFile(logFile) //nolint:gosec // a test's file
	text := string(data)
	if !strings.Contains(text, "while the distribution was down: ") || !strings.Contains(text, " early 010\n") ||
		strings.Contains(text, " early 009\n") || strings.Index(text, " early 209\n") > strings.Index(text, "late\n") {
		t.Errorf("the distribution's log:\n%s", data)
	}
}

// recordConn is a link that reads from r, and records what it is sent.
type recordConn struct {
	io.Reader
	mu   sync.Mutex
	sent bytes.Buffer
}

func (c *recordConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sent.Write(p)
}

func (c *recordConn) Close() error { return nil }
func (c *recordConn) Wait() error  { return nil }

func (c *recordConn) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sent.String()
}

// attach has s use conn as its running link, and ends it with the test.
func attach(t *testing.T, s *Service, conn Conn) *linkConn {
	t.Helper()
	c := newLinkConn(conn)
	s.mu.Lock()
	s.conn = c
	s.mu.Unlock()
	go s.sendLines(c)
	t.Cleanup(func() {
		_ = conn.Close()
		s.down(c)
		within(t, "sendLines to return", c.done)
	})
	return c
}

// within waits for done, failing after a while.
func within(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// The distribution's own lines go into the log, and not back to it.
func TestServiceLogNotEchoed(t *testing.T) {
	logs := &logBuffer{}
	s := New(newFake(t, baseConf), log.New(logs, "", 0))
	var from bytes.Buffer
	if err := wsl.NewReport(wsl.KindLog).Set("Line", "from the distribution").Encode(&from); err != nil {
		t.Fatal(err)
	}
	c := &recordConn{Reader: &from}
	attach(t, s, c)
	if err := s.read(c, make(chan linkState, 1), make(chan struct{}, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("read: %v", err)
	}
	s.Log.Printf("from Windows")
	if !strings.Contains(logs.String(), "distribution: from the distribution\n") || !strings.Contains(logs.String(), "from Windows\n") {
		t.Errorf("log:\n%s", logs)
	}
	eventually(t, "the line from Windows", func() bool { return strings.Contains(c.String(), "Line = from Windows") })
	if sent := c.String(); strings.Contains(sent, "from the distribution") {
		t.Errorf("sent to the distribution:\n%s", sent)
	}
}

// stuckConn is a link that never reads what it is sent, until it is closed.
type stuckConn struct {
	io.Reader
	w *io.PipeWriter
}

func newStuckConn() *stuckConn {
	_, w := io.Pipe()
	return &stuckConn{Reader: strings.NewReader(""), w: w}
}

func (c *stuckConn) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *stuckConn) Close() error                { return c.w.Close() }
func (c *stuckConn) Wait() error                 { return nil }

// Logging does not wait for a link that does not read: the lines wait for
// the next link, the last maxBacklog of them, in order.
func TestServiceLogLinkNotReading(t *testing.T) {
	logs := &logBuffer{}
	s := New(newFake(t, baseConf), log.New(logs, "", 0))
	conn := newStuckConn()
	c := attach(t, s, conn)
	// sendLines holds one queue at most, which it cannot send; the next
	// overflows.
	const n = 2*maxQueue + 10
	logged := make(chan struct{})
	go func() {
		for i := range n {
			s.Log.Printf("line %03d", i)
		}
		close(logged)
	}()
	within(t, "the lines to be logged", logged)
	if !strings.Contains(logs.String(), fmt.Sprintf("line %03d\n", n-1)) {
		t.Errorf("log:\n%s", logs)
	}
	s.mu.Lock()
	waiting := len(s.backlog)
	s.mu.Unlock()
	if waiting == 0 {
		t.Error("no line waits for the next link")
	}

	// Once the link ends, every line that was not sent waits for the next.
	_ = conn.Close()
	s.down(c)
	within(t, "sendLines to return", c.done)
	s.mu.Lock()
	backlog := slices.Clone(s.backlog)
	s.mu.Unlock()
	if len(backlog) != maxBacklog {
		t.Fatalf("%d lines wait", len(backlog))
	}
	for i, l := range backlog {
		if want := fmt.Sprintf(" line %03d", n-maxBacklog+i); !strings.HasSuffix(l, want) {
			t.Fatalf("waiting line %d is %q, not ...%q", i, l, want)
		}
	}
}

// Lines that overflow to the backlog before sendLines takes the rest stay
// before the rest when the link fails.
func TestServiceLogOverflowBeforeSend(t *testing.T) {
	s := New(newFake(t, baseConf), log.New(&logBuffer{}, "", 0))
	conn := newStuckConn()
	_ = conn.Close() // every write fails
	c := newLinkConn(conn)
	s.mu.Lock()
	s.conn = c
	s.mu.Unlock()
	// Twice over maxQueue, and some lines after, before sendLines runs.
	const n = 2*maxQueue + 10
	for i := range n {
		s.Log.Printf("line %03d", i)
	}
	go s.sendLines(c)
	within(t, "sendLines to return", c.done)
	s.down(c)
	s.mu.Lock()
	backlog := slices.Clone(s.backlog)
	s.mu.Unlock()
	if len(backlog) != maxBacklog {
		t.Fatalf("%d lines wait", len(backlog))
	}
	for i, l := range backlog {
		if want := fmt.Sprintf(" line %03d", n-maxBacklog+i); !strings.HasSuffix(l, want) {
			t.Fatalf("waiting line %d is %q, not ...%q", i, l, want)
		}
	}
}

// The lines reach the distribution in the order they were logged.
func TestServiceLogOrder(t *testing.T) {
	f := newFake(t, baseConf)
	s, _ := start(t, f)
	eventually(t, "the state", statusHas(s, "Jobs running: 0"))
	const n = 300
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range n {
			s.Log.Printf("ordered %03d", i)
		}
	})
	wg.Wait()
	logFile := filepath.Join(f.lp.Run, "log")
	eventually(t, "the last line", fileHas(logFile, fmt.Sprintf("ordered %03d", n-1)))
	data, _ := os.ReadFile(logFile) //nolint:gosec // a test's file
	var got []string
	for l := range strings.Lines(string(data)) {
		if strings.HasPrefix(l, "ordered ") {
			got = append(got, strings.TrimSpace(l))
		}
	}
	if len(got) != n {
		t.Fatalf("%d lines reached the distribution", len(got))
	}
	for i, l := range got {
		if want := fmt.Sprintf("ordered %03d", i); l != want {
			t.Fatalf("line %d is %q, not %q", i, l, want)
		}
	}
}

// A line too long for the link is cut, and says so; the log keeps it whole.
func TestServiceLogClip(t *testing.T) {
	logs := &logBuffer{}
	s := New(newFake(t, baseConf), log.New(logs, "", 0))
	c := &recordConn{Reader: strings.NewReader("")}
	attach(t, s, c)
	long := strings.Repeat("é", 300<<10) // two bytes each: past wsl.MaxReport
	s.Log.Print(long)
	s.Log.Print("after")
	eventually(t, "the line after", func() bool { return strings.Contains(c.String(), "Line = after") })
	if !strings.Contains(logs.String(), long+"\n") {
		t.Error("the log lost the long line")
	}
	dec := wsl.NewDecoder(strings.NewReader(c.String()))
	r, err := dec.Decode()
	if err != nil {
		t.Fatal(err)
	}
	line, _ := r.Get("Line")
	if want := fmt.Sprintf(" ... (%d more bytes)", len(long)-maxLine); len(line) > maxLine+len(want) ||
		!strings.HasSuffix(line, want) || !strings.HasPrefix(line, "éé") || !utf8.ValidString(line) {
		t.Errorf("sent a line of %d bytes ending %q", len(line), line[max(0, len(line)-40):])
	}
}

// The distribution starts again for a new wsl.conf only once no job runs,
// and the virtual machine for new .wslconfig settings.
func TestServiceRestart(t *testing.T) {
	f := newFake(t, baseConf)
	write(t, f.lp.WSLConf, "# an older wsl.conf\n")
	job := filepath.Join(f.lp.Jobs, "docker-1.scope")
	if err := os.Mkdir(job, 0o755); err != nil {
		t.Fatal(err)
	}
	s, logs := start(t, f)
	eventually(t, "the new wsl.conf written", fileHas(f.lp.WSLConf, "[interop]"))
	// Windows stays awake once a state with the job came: that state did
	// not restart the distribution.
	eventually(t, "Windows kept awake", func() bool {
		awake := false
		f.get(func() { awake = f.awake })
		return awake
	})
	f.get(func() {
		if len(f.restarts) != 0 {
			t.Fatalf("restarted while a job ran: %v", f.restarts)
		}
	})
	if err := os.Remove(job); err != nil {
		t.Fatal(err)
	}
	links := func(n int) func() bool {
		return func() bool {
			got := 0
			f.get(func() { got = f.links })
			return got >= n
		}
	}
	eventually(t, "the second link", links(2))
	f.get(func() {
		f.vmStale = true
		if len(f.restarts) != 1 || f.restarts[0] || f.awake {
			t.Errorf("restarts = %v, awake = %v", f.restarts, f.awake)
		}
	})
	eventually(t, "the third link", links(3))
	f.get(func() {
		if len(f.restarts) != 2 || !f.restarts[1] {
			t.Errorf("restarts = %v, want [false true]", f.restarts)
		}
	})
	if !strings.Contains(logs.String(), "restarting WSL's virtual machine") ||
		!strings.Contains(logs.String(), "restarting the distribution") {
		t.Errorf("log:\n%s", logs)
	}
	// It is no problem of the link's.
	if strings.Contains(logs.String(), "link: ") || strings.Contains(strings.Join(s.status(), "\n"), "Problem: ") {
		t.Errorf("status %q, log:\n%s", s.status(), logs)
	}
}

// client talks to the service as htc-wsl does over the pipe.
type client struct {
	t   *testing.T
	c   net.Conn
	dec *wsl.Decoder
}

func newClient(t *testing.T, s *Service, who Client) *client {
	a, b := net.Pipe()
	go func() { _ = s.Serve(context.Background(), b, who); _ = b.Close() }()
	t.Cleanup(func() { _ = a.Close() })
	return &client{t: t, c: a, dec: wsl.NewDecoder(a)}
}

func (c *client) do(command string) (lines []string, code string) {
	c.t.Helper()
	return c.send(wsl.NewReport(KindControl).Set("Command", command))
}

// send sends a command's report, as htc-wsl does for one with arguments.
func (c *client) send(r *wsl.Report) (lines []string, code string) {
	c.t.Helper()
	if err := r.Encode(c.c); err != nil {
		c.t.Fatal(err)
	}
	for {
		r, err := c.dec.Decode()
		if err != nil {
			c.t.Fatal(err)
		}
		if l, ok := r.Get("Line"); ok {
			lines = append(lines, l)
		}
		if e, ok := r.Get("Exit"); ok {
			return lines, e
		}
	}
}

func TestServiceControl(t *testing.T) {
	f := newFake(t, baseConf+"ZYGOTE_WSL_USERS_MAY_PAUSE = False\n")
	s, logs := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	eventually(t, "the settings", func() bool { return s.status() != nil && s.settingsLoaded() })

	user := newClient(t, s, Client{Session: 2, User: `PC\ann`})
	lines, code := user.do("status")
	if code != "0" || !strings.Contains(strings.Join(lines, "\n"), "Distribution: running") ||
		lines[len(lines)-1] != "ran htc-zygote status" || !slices.Contains(lines, "GPU: lent; the owner last used it 30m34s ago") {
		t.Errorf("status: %s %q", code, lines)
	}
	if _, code := user.do("pause"); code != "2" {
		t.Errorf("a user paused: %s", code)
	}
	if _, code := user.do("enroll"); code != "2" {
		t.Errorf("a user enrolled: %s", code)
	}
	if _, code := user.do("rm"); code != "2" {
		t.Errorf("rm: %s", code)
	}
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if lines, code := admin.do("pause"); code != "0" || lines[0] != "ran htc-zygote pause" {
		t.Errorf("pause: %s %q", code, lines)
	}
	if lines, code := admin.do("enroll"); code != "0" || lines[len(lines)-1] != "To try again: htc-wsl enroll" {
		t.Errorf("enroll: %s %q", code, lines)
	}
	if lines, code := admin.do("logs"); code != "0" || lines[0] != "a log line" {
		t.Errorf("logs: %s %q", code, lines)
	}
	if !strings.Contains(logs.String(), `PC\it asked to pause`) {
		t.Errorf("log:\n%s", logs)
	}

	// A session's helper.
	if err := wsl.NewReport(KindInput).Set("IdleMs", "1500").Encode(user.c); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the input", func() bool {
		var r wsl.HelperReport
		f.get(func() { r = f.inputs[2] })
		return r == wsl.HelperReport{Idle: 1500 * time.Millisecond}
	})
	if err := wsl.NewReport(KindInput).Set("IdleMs", "20").Set("FullScreen", "True").Encode(user.c); err != nil {
		t.Fatal(err)
	}
	eventually(t, "full screen", func() bool {
		var r wsl.HelperReport
		f.get(func() { r = f.inputs[2] })
		return r == wsl.HelperReport{Idle: 20 * time.Millisecond, FullScreen: true, FullScreenKnown: true}
	})
}

func TestGPUStatus(t *testing.T) {
	for _, c := range []struct {
		g    wsl.GPU
		want []string
	}{
		{wsl.GPUOff(wsl.NoGPU), []string{"GPU: not lent (the PC has no NVIDIA GPU)"}},
		{wsl.GPU{Lent: true, Reason: "htc-fleet's virtual machine: its memory process cannot be found"},
			[]string{"GPU: lent; whether the owner uses it cannot be told (htc-fleet's virtual machine: its memory process cannot be found)"}},
		{wsl.GPU{OK: true, Lent: true, Measured: true, FullScreen: true, TotalMemoryMB: 8192, Load: 0.5, LoadPeak: 0.97,
			Engine: "3D", VideoLoad: 0.01, MemoryMB: 3000, FleetMemoryMB: 0, FleetLoad: 0},
			[]string{"GPU: lent; the owner last used it 0s ago", "  A program is full screen",
				"  Owner's load: 0.50 over a minute, 0.97 at most (3D); video 0.01",
				"  Memory: the owner's 3000 MB, the jobs' 0 MB, of 8192 MB", "  Jobs' load: 0.00"}},
	} {
		if got := gpuStatus(c.g); !slices.Equal(got, c.want) {
			t.Errorf("%+v:\n%q", c.g, got)
		}
	}
}

// A command stops in the distribution when its client hangs up, and a client
// gives one command at a time.
func TestServiceControlHangUp(t *testing.T) {
	f := newFake(t, baseConf)
	block := make(chan struct{})
	f.block = block
	s, _ := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	eventually(t, "the settings", func() bool { return s.status() != nil && s.settingsLoaded() })

	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	ran := func(want string) func() bool {
		return func() bool {
			found := false
			f.get(func() {
				found = slices.ContainsFunc(f.ran, func(a []string) bool { return strings.Join(a, " ") == want })
			})
			return found
		}
	}
	if err := wsl.NewReport(KindControl).Set("Command", "enroll").Encode(admin.c); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the enrollment", ran("htc-zygote enroll"))
	if lines, code := admin.do("status"); code != "2" || len(lines) != 1 || lines[0] != "one command at a time" {
		t.Errorf("a second command: %s %q", code, lines)
	}
	_ = admin.c.Close()
	eventually(t, "the enrollment to stop", func() bool {
		var stopped []string
		f.get(func() { stopped = slices.Clone(f.cancelled) })
		return slices.Equal(stopped, []string{"htc-zygote enroll"})
	})

	close(block)
	other := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if lines, code := other.do("enroll"); code != "0" || lines[0] != "ran htc-zygote enroll" {
		t.Errorf("enroll again: %s %q", code, lines)
	}
}

func (s *Service) settingsLoaded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings != nil
}

func TestAllowed(t *testing.T) {
	may := &wsl.Settings{UsersMayPause: true}
	user, admin := Client{Console: true, SID: annSID}, Client{Admin: true}
	away := Client{SID: annSID}
	for _, c := range []struct {
		cmd  string
		c    Client
		s    *wsl.Settings
		want bool
	}{
		{"status", user, nil, true},
		{"pause", user, may, true},
		{"resume", user, may, true},
		{"pause", user, &wsl.Settings{}, false},
		{"pause", user, nil, false},
		{"pause", admin, nil, true},
		{"enroll", user, may, false},
		{"key", user, may, false},
		{"logs", user, may, false},
		{"enroll", admin, nil, true},
		{"shell", admin, may, false},
		{Uninstall, admin, may, false},
		{Uninstall, Client{System: true}, nil, true},
		{Restart, user, may, false},
		{Restart, admin, nil, true},
		{Glance, user, nil, true},
		{Glance, away, nil, true},
		{"pause", away, may, false},
		{"resume", away, may, false},
		{"pause", Client{Console: true}, may, false},
		{"pause", Client{Admin: true, Console: false}, &wsl.Settings{}, true},
	} {
		if got := Allowed(c.cmd, c.c, c.s); got != c.want {
			t.Errorf("Allowed(%s, %+v, %+v) = %v", c.cmd, c.c, c.s, got)
		}
	}
}

// Status says why htc-zygote is not installed.
func TestServiceStatusProblem(t *testing.T) {
	f := newFake(t, baseConf)
	f.noZygote = true
	s, logs := start(t, f)
	c := newClient(t, s, Client{})
	has := func(want string) func() bool {
		return func() bool {
			lines, _ := c.do("status")
			return slices.Contains(lines, want)
		}
	}
	const problem = "installing htc-zygote: exit 1: Docker does not answer"
	eventually(t, "the problem", has("Problem: "+problem))
	if !strings.Contains(logs.String(), problem) {
		t.Errorf("log:\n%s", logs)
	}
}

// When the distribution cannot be readied, status says what the service
// does, the problem and, for a problem that someone must fix, what to do.
func TestServiceStatusAdvice(t *testing.T) {
	f := newFake(t, baseConf)
	f.prepareErr = &wsl.ImportError{Cause: "WSL is not installed for every account on this PC",
		Next: "install WSL for every account", WSL: "Error code: Wsl/E_ACCESSDENIED", Err: errors.New("exit status 0xffffffff")}
	s, _ := start(t, f)
	c := newClient(t, s, Client{})
	var lines []string
	eventually(t, "the advice", func() bool {
		lines, _ = c.do("status")
		return slices.Contains(lines, "What to do: install WSL for every account")
	})
	if !slices.Contains(lines, "Problem: importing the distribution failed: WSL is not installed for every account on this PC. "+
		"WSL said: Error code: Wsl/E_ACCESSDENIED") {
		t.Errorf("status:\n%s", strings.Join(lines, "\n"))
	}
	if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "Step: ") }) {
		t.Errorf("status without the step:\n%s", strings.Join(lines, "\n"))
	}

	// A problem that passes by itself has no advice.
	f.get(func() { f.prepareErr = errors.New("htc-fleet's registry: busy") })
	eventually(t, "the advice gone", func() bool {
		lines, _ = c.do("status")
		return slices.Contains(lines, "Problem: htc-fleet's registry: busy") &&
			!slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "What to do: ") })
	})
	f.get(func() { f.prepareErr = nil })
	eventually(t, "the distribution", func() bool {
		lines, _ = c.do("status")
		return slices.Contains(lines, "Distribution: running") &&
			!slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "Step: ") })
	})
}

// A command in flight when the link ends is answered.
func TestServiceCommandWhenDown(t *testing.T) {
	f := newFake(t, baseConf)
	s := New(f, log.New(io.Discard, "", 0))
	if _, err := s.command(context.Background(), "status", func(string) {}); err == nil ||
		!strings.Contains(err.Error(), "not running") {
		t.Fatalf("a command with no link: %v", err)
	}
	s, _ = start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	unblock := make(chan struct{})
	f.get(func() { f.block = unblock })
	done := make(chan error, 1)
	go func() {
		_, err := s.command(context.Background(), "enroll", func(string) {})
		done <- err
	}()
	eventually(t, "the command running", func() bool {
		n := 0
		f.get(func() { n = len(f.ran) })
		return n > 0
	})
	f.get(func() { _ = f.current.Close() })
	select {
	case err := <-done:
		if err == nil {
			t.Error("a command whose link ended was answered as done")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command was not answered")
	}
	close(unblock)
}

// When the link does not start, fleetd hears of it, once per gap.
func TestServiceDistress(t *testing.T) {
	f := newFake(t, baseConf)
	f.linkErr = errors.New("WSL is not installed")
	logs := &logBuffer{}
	s := New(f, log.New(logs, "", 0))
	s.Timing = Timing{Report: 10 * time.Millisecond, Reload: time.Hour, Backoff: time.Millisecond,
		MaxBackoff: 2 * time.Millisecond, Steady: time.Hour, Silent: time.Hour, DistressAt: 20 * time.Millisecond, DistressGap: time.Hour}
	var mu sync.Mutex
	var problems []string
	s.Distress = func(_ context.Context, _ *wsl.Settings, problem string) error {
		mu.Lock()
		problems = append(problems, problem)
		mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	eventually(t, "a distress report", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(problems) > 0
	})
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(problems) != 1 || !strings.Contains(problems[0], "WSL is not installed") {
		t.Errorf("problems = %q", problems)
	}
	if lines := s.status(); !strings.Contains(strings.Join(lines, "\n"), "Problem: starting the link: WSL is not installed") {
		t.Errorf("status = %q", lines)
	}
}

// bubble is Windows for the service in a synctest bubble: run says what each
// link does.
type bubble struct {
	*fake
	run func(n int, states *io.PipeWriter, gone <-chan struct{})
	n   int
}

type bubbleConn struct {
	*io.PipeReader
	done chan struct{}
	stop context.CancelFunc
}

func (c *bubbleConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *bubbleConn) Close() error                { c.stop(); return nil }
func (c *bubbleConn) Wait() error                 { <-c.done; return nil }

func (b *bubble) Link(ctx context.Context) (Conn, error) {
	b.n++
	r, w := io.Pipe()
	ctx, stop := context.WithCancel(ctx)
	c := &bubbleConn{PipeReader: r, done: make(chan struct{}), stop: stop}
	go func(n int) {
		defer close(c.done)
		b.run(n, w, ctx.Done())
		_ = w.Close()
	}(b.n)
	return c, nil
}

// talk sends a state every five seconds for d, as a link does.
func talk(w *io.PipeWriter, gone <-chan struct{}, d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		_ = wsl.NewReport(wsl.KindState).Set("JobsRunning", "0").Set("WslConfCurrent", "true").Encode(w)
		select {
		case <-gone:
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// distresses runs the service for d in the bubble, and returns when fleetd
// heard from it and what.
func distresses(t *testing.T, d time.Duration, run func(n int, w *io.PipeWriter, gone <-chan struct{})) (at []time.Duration, problems []string, links int) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		b := &bubble{fake: newFake(t, baseConf), run: run}
		s := New(b, log.New(io.Discard, "", 0))
		began := time.Now()
		s.Distress = func(_ context.Context, _ *wsl.Settings, problem string) error {
			at, problems = append(at, time.Since(began)), append(problems, problem)
			return nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), d)
		defer cancel()
		s.Run(ctx)
		links = b.n
	})
	return at, problems, links
}

// The time that the distribution has been down for starts again after a link
// that ran well.
func TestServiceDownSince(t *testing.T) {
	at, problems, _ := distresses(t, 4*time.Hour, func(n int, w *io.PipeWriter, gone <-chan struct{}) {
		if n == 2 {
			talk(w, gone, 2*time.Hour)
		}
	})
	if len(at) != 1 || at[0] < 2*time.Hour+15*time.Minute || at[0] > 2*time.Hour+25*time.Minute {
		t.Errorf("fleetd heard at %v: %q", at, problems)
	}
}

// A link that says nothing more is ended, and fleetd hears of it if that goes
// on.
func TestServiceSilentLink(t *testing.T) {
	at, problems, links := distresses(t, time.Hour, func(n int, w *io.PipeWriter, gone <-chan struct{}) {
		if n == 1 {
			talk(w, gone, 10*time.Minute)
		}
		<-gone
	})
	if links < 4 || len(at) != 1 || !strings.Contains(problems[0], "the distribution said nothing for 5m0s") {
		t.Errorf("%d links; fleetd heard at %v: %q", links, at, problems)
	}
}

// A report that did not reach fleetd is sent again soon, and one that did only
// after the gap.
func TestServiceDistressAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &bubble{fake: newFake(t, baseConf), run: func(int, *io.PipeWriter, <-chan struct{}) {}}
		s := New(b, log.New(io.Discard, "", 0))
		began := time.Now()
		var at []time.Duration
		s.Distress = func(context.Context, *wsl.Settings, string) error {
			at = append(at, time.Since(began))
			if len(at) < 3 {
				return errors.New("no network")
			}
			return nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Hour)
		defer cancel()
		s.Run(ctx)
		if len(at) != 4 || at[2] > 90*time.Minute || at[3]-at[2] < s.Timing.DistressGap {
			t.Errorf("tries at %v", at)
		}
	})
}

func TestDistresser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reporting.key")
	key, err := ReportingKey(path)
	if err != nil {
		t.Fatal(err)
	}

	// Sent to fleetd.
	var got []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != api.DistressPath {
			http.NotFound(w, r)
			return
		}
		got, _ = io.ReadAll(r.Body)
	}))
	defer srv.Close()
	d := &Distresser{Key: key, Machine: func() wsl.Machine { return wsl.Machine{Hostname: "PC-1"} }, Client: srv.Client()}
	if err := d.Send(context.Background(), &wsl.Settings{URL: srv.URL + "/"}, "down"); err != nil {
		t.Fatal(err)
	}
	u, err := distress.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := u.Verify(); err != nil || r.Problem != "down" || r.Machine.Hostname != "PC-1" || !r.Key.Equal(key.PublicKey()) {
		t.Fatalf("fleetd got %+v, %v", r, err)
	}

	// The key is kept.
	again, err := ReportingKey(path)
	if err != nil || !again.PublicKey().Equal(key.PublicKey()) {
		t.Fatalf("the key changed: %v", err)
	}
}

// Distress reports trust the certificate authorities of
// AUTH_SSL_CLIENT_CAFILE, besides Windows'.
func TestDistresserCA(t *testing.T) {
	key, err := ReportingKey(filepath.Join(t.TempDir(), "reporting.key"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	d := &Distresser{Key: key, Machine: func() wsl.Machine { return wsl.Machine{} }, Client: &http.Client{Timeout: time.Minute}}
	if err := d.Send(t.Context(), &wsl.Settings{URL: srv.URL}, "down"); err == nil {
		t.Fatal("trusted a certificate authority that nothing names")
	}
	if err := d.Send(t.Context(), &wsl.Settings{URL: srv.URL, CAFile: "ca.pem", CA: ca}, "down"); err != nil {
		t.Fatal(err)
	}
	if d.Client.Transport != nil {
		t.Error("the client given was changed")
	}
}

// The certificate authorities of AUTH_SSL_CLIENT_CAFILE reach the
// distribution, and follow changes to the file.
func TestServiceCA(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "ca.pem")
	first := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: testCert(t)})
	write(t, file, string(first))
	f := newFake(t, baseConf+"AUTH_SSL_CLIENT_CAFILE = "+file+"\n")
	start(t, f)
	eventually(t, "the certificates", fileHas(f.lp.CA, string(first)))
	eventually(t, "the setting that names them",
		fileHas(filepath.Join(f.lp.ZygoteDir, "20-windows-90-ca.conf"), "AUTH_SSL_CLIENT_CAFILE = "+wsl.ZygoteCA))
	second := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: testCert(t)})
	write(t, file, string(second))
	eventually(t, "the new certificates", fileHas(f.lp.CA, string(second)))
}

// testCert is a new certificate authority, in DER.
func testCert(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func TestOnlyFleetd(t *testing.T) {
	const f = "https://fleet.example.org"
	for in, want := range map[string]string{
		"Open https://fleet.example.org/device?code=AB12 and enter AB12": "Open https://fleet.example.org/device?code=AB12 and enter AB12",
		"Open https://fleet.example.org.evil.test/device":                "Open (an address not under FLEETD_URL)",
		"Open http://fleet.example.org/device":                           "Open (an address not under FLEETD_URL)",
		"Code: AB12":                                                     "Code: AB12",
		"see https://fleet.example.org":                                  "see https://fleet.example.org",
	} {
		if got := OnlyFleetd(in, f+"/"); got != want {
			t.Errorf("OnlyFleetd(%q) = %q", in, got)
		}
	}
	if got := OnlyFleetd("https://fleet.example.org/x", ""); got != "(an address not under FLEETD_URL)" {
		t.Errorf("with no FLEETD_URL: %q", got)
	}
}

// Uninstall stops the link for good and removes the distribution, for the
// installer alone.
func TestServiceUninstall(t *testing.T) {
	f := newFake(t, baseConf)
	s, _ := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if lines, code := admin.do(Uninstall); code != "2" || len(lines) != 1 || !strings.Contains(lines[0], `PC\it`) {
		t.Errorf("an administrator uninstalled: %s %q", code, lines)
	}
	installer := newClient(t, s, Client{User: `NT AUTHORITY\SYSTEM`, Admin: true, System: true})
	if lines, code := installer.do(Uninstall); code != "0" || !slices.Contains(lines, "unregistered") {
		t.Fatalf("uninstall: %s %q", code, lines)
	}
	// Again: it answers, and no link started in between.
	if _, code := installer.do(Uninstall); code != "0" {
		t.Errorf("uninstall again: %s", code)
	}
	var removed []int
	f.get(func() { removed = slices.Clone(f.removed) })
	if len(removed) != 2 || removed[0] != removed[1] {
		t.Errorf("links when removed: %v", removed)
	}
	if lines, _ := admin.do("status"); !slices.Contains(lines, "Problem: removed, for the uninstall") {
		t.Errorf("status: %q", lines)
	}
}

// Uninstall while the link does not start.
func TestServiceUninstallWhenDown(t *testing.T) {
	f := newFake(t, baseConf)
	f.linkErr = errors.New("wsl.exe: no")
	s, _ := start(t, f)
	installer := newClient(t, s, Client{System: true})
	if lines, code := installer.do(Uninstall); code != "0" || !slices.Contains(lines, "unregistered") {
		t.Fatalf("uninstall: %s %q", code, lines)
	}
}

// restart is "htc-wsl restart" with its arguments.
func restart(t *testing.T, args ...string) *wsl.Report {
	t.Helper()
	r, err := RestartRequest(args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRestartRequest(t *testing.T) {
	for _, c := range []struct {
		args      []string
		vm, force string
	}{
		{nil, "false", "false"},
		{[]string{"-vm"}, "true", "false"},
		{[]string{"-force", "-vm"}, "true", "true"},
	} {
		r := restart(t, c.args...)
		cmd, _ := r.Get("Command")
		vm, _ := r.Get("VM")
		force, _ := r.Get("Force")
		if r.Kind != KindControl || cmd != Restart || vm != c.vm || force != c.force {
			t.Errorf("%q: %s", c.args, r.Text())
		}
	}
	var out bytes.Buffer
	if _, err := RestartRequest([]string{"-h"}, &out); !errors.Is(err, flag.ErrHelp) || !strings.Contains(out.String(), "containers") {
		t.Errorf("-h: %v %q", err, out.String())
	}
	out.Reset()
	if _, err := RestartRequest([]string{"now"}, &out); err == nil || !strings.Contains(out.String(), `"now"`) {
		t.Errorf("an argument: %v %q", err, out.String())
	}
}

// links waits for the link to have started n times.
func (f *fake) linksAtLeast(n int) func() bool {
	return func() bool {
		got := 0
		f.get(func() { got = f.links })
		return got >= n
	}
}

// statusHas says whether the service's status has the line.
func statusHas(s *Service, want string) func() bool {
	return func() bool { return slices.Contains(s.status(), want) }
}

// An administrator restarts the distribution, and WSL's virtual machine,
// and the service starts the link again; a user may not.
func TestServiceForcedRestart(t *testing.T) {
	f := newFake(t, baseConf)
	s, logs := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	eventually(t, "the settings", func() bool { return s.settingsLoaded() })
	eventually(t, "the state", statusHas(s, "Jobs running: 0"))

	user := newClient(t, s, Client{Session: 2, User: `PC\ann`})
	if lines, code := user.send(restart(t)); code != "2" || len(lines) != 1 || !strings.Contains(lines[0], "Run as administrator") {
		t.Errorf("a user restarted: %s %q", code, lines)
	}
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	lines, code := admin.send(restart(t))
	if code != "0" || !strings.Contains(lines[len(lines)-1], "the service starts it again") {
		t.Errorf("restart: %s %q", code, lines)
	}
	eventually(t, "the second link", f.linksAtLeast(2))
	f.get(func() {
		if !slices.Equal(f.restarts, []bool{false}) {
			t.Errorf("restarts = %v", f.restarts)
		}
	})
	// The line reaches the new boot's log, which htc-zygote sends fleetd.
	eventually(t, "the log in the distribution",
		fileHas(filepath.Join(f.lp.Run, "log"), `restarting the distribution: asked by PC\it`))

	// WSL stops the idle machine, which the service cannot see.
	f.get(func() { f.vmStale = true })
	eventually(t, "the state", statusHas(s, "Jobs running: 0"))
	lines, code = admin.send(restart(t, "-vm"))
	if code != "0" || !slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, "idle for 1m0s") }) ||
		!strings.Contains(lines[len(lines)-1], "whether it did cannot be seen from here") {
		t.Errorf("restart -vm: %s %q", code, lines)
	}
	if !strings.Contains(logs.String(), `restarting the distribution and WSL's virtual machine: asked by PC\it`) {
		t.Errorf("log:\n%s", logs)
	}
	// The virtual machine still counts as stale, so the service restarts it
	// for its settings, once no jobs run.
	eventually(t, "the restart for the settings", func() bool {
		n := 0
		f.get(func() { n = len(f.restarts) })
		return n >= 3
	})
	f.get(func() {
		if !slices.Equal(f.restarts[:3], []bool{false, true, true}) || f.vmStale {
			t.Errorf("restarts = %v, vmStale = %v", f.restarts, f.vmStale)
		}
	})

	// A shutdown is seen.
	eventually(t, "the link", statusHas(s, "Jobs running: 0"))
	current := 0
	f.get(func() { f.vmShutdown, current = true, f.vmCurrent })
	lines, code = admin.send(restart(t, "-vm"))
	if code != "0" || !strings.HasPrefix(lines[len(lines)-1], "Stopped the distribution and WSL's virtual machine; ") {
		t.Errorf("restart -vm with a shutdown: %s %q", code, lines)
	}
	f.get(func() {
		if f.vmCurrent != current+1 {
			t.Errorf("VMCurrent called %d times, after %d", f.vmCurrent, current)
		}
	})

	// It is no problem of the link's.
	eventually(t, "the distribution", statusHas(s, "Distribution: running"))
	if strings.Contains(logs.String(), "link: ") || strings.Contains(strings.Join(s.status(), "\n"), "Problem: ") {
		t.Errorf("status %q, log:\n%s", s.status(), logs)
	}
}

// While jobs run, a restart needs -force.
func TestServiceForcedRestartJobs(t *testing.T) {
	f := newFake(t, baseConf)
	if err := os.Mkdir(filepath.Join(f.lp.Jobs, "docker-1.scope"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ := start(t, f)
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	eventually(t, "the job", statusHas(s, "Jobs running: 1"))
	if lines, code := admin.send(restart(t)); code != "1" || len(lines) != 1 || !strings.Contains(lines[0], "htc-wsl restart -force") {
		t.Errorf("restart with a job: %s %q", code, lines)
	}
	f.get(func() {
		if len(f.restarts) != 0 {
			t.Errorf("restarts = %v", f.restarts)
		}
	})
	if lines, code := admin.send(restart(t, "-force")); code != "0" {
		t.Errorf("restart -force: %s %q", code, lines)
	}
	f.get(func() {
		if !slices.Equal(f.restarts, []bool{false}) {
			t.Errorf("restarts = %v", f.restarts)
		}
	})
}

// While whether jobs run is not known, a restart needs -force: the link
// ended though the distribution may run, or a link has not said yet.
func TestServiceForcedRestartUnknown(t *testing.T) {
	f := newFake(t, baseConf)
	s, _ := start(t, f)
	eventually(t, "the state", statusHas(s, "Jobs running: 0"))
	f.get(func() {
		f.linkErr = errors.New("wsl.exe: no")
		_ = f.current.Close()
	})
	eventually(t, "the link down", statusHas(s, "Distribution: not running"))
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	lines, code := admin.send(restart(t))
	if code != "1" || len(lines) != 1 || !strings.HasPrefix(lines[0], "Whether jobs are running is not known: the distribution has not said since 20") ||
		!strings.Contains(lines[0], "htc-wsl restart -force") {
		t.Errorf("restart with the link down: %s %q", code, lines)
	}
	f.get(func() {
		if len(f.restarts) != 0 {
			t.Errorf("restarts = %v", f.restarts)
		}
	})

	// A link that has not said what runs.
	s = New(f, log.New(io.Discard, "", 0))
	s.conn = &linkConn{}
	if got := s.jobsRefusal(); !strings.Contains(got, "has not said since the service started") {
		t.Errorf("a new link: %q", got)
	}
	s.state = linkState{known: true}
	if got := s.jobsRefusal(); got != "" {
		t.Errorf("no jobs: %q", got)
	}
}

// holdPrepare has Prepare wait, and waits for the service to be in it.
func holdPrepare(t *testing.T, f *fake) chan struct{} {
	t.Helper()
	hold := make(chan struct{})
	f.get(func() { f.hold = hold })
	eventually(t, "Prepare", func() bool {
		in := false
		f.get(func() { in = f.preparing })
		return in
	})
	return hold
}

// readUntil reads a command's lines until one has want, or it ends.
func (c *client) readUntil(want string) (lines []string, code string) {
	c.t.Helper()
	for {
		r, err := c.dec.Decode()
		if err != nil {
			c.t.Fatal(err)
		}
		l, ok := r.Get("Line")
		if ok {
			lines = append(lines, l)
		}
		if e, ok := r.Get("Exit"); ok {
			return lines, e
		}
		if want != "" && strings.Contains(l, want) {
			return lines, ""
		}
	}
}

// A request that waited while the service was busy is checked again: a job
// that started meanwhile stops the restart.
func TestServiceForcedRestartStale(t *testing.T) {
	f := newFake(t, baseConf)
	s, _ := start(t, f)
	eventually(t, "the state", statusHas(s, "Jobs running: 0"))
	hold := holdPrepare(t, f)
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if err := restart(t).Encode(admin.c); err != nil {
		t.Fatal(err)
	}
	if lines, code := admin.readUntil("the service is busy"); code != "" ||
		lines[len(lines)-1] != "the service is busy (reading the settings again), and restarts the distribution once it is done" {
		t.Fatalf("restart: %s %q", code, lines)
	}
	if err := os.Mkdir(filepath.Join(f.lp.Jobs, "docker-1.scope"), 0o755); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the job", statusHas(s, "Jobs running: 1"))
	close(hold)
	lines, code := admin.readUntil("")
	if code != "1" || !strings.HasPrefix(lines[len(lines)-1], "Jobs are running (1)") ||
		slices.Contains(lines, "restarting the distribution") {
		t.Errorf("restart: %s %q", code, lines)
	}
	f.get(func() {
		if len(f.restarts) != 0 {
			t.Errorf("restarts = %v", f.restarts)
		}
	})
}

// Hanging up drops a request that waits for the service; a restart that has
// begun goes on.
func TestServiceForcedRestartHangUp(t *testing.T) {
	f := newFake(t, baseConf)
	s, logs := start(t, f)
	eventually(t, "the state", statusHas(s, "Jobs running: 0"))
	hold := holdPrepare(t, f)
	a, b := net.Pipe()
	served := make(chan struct{})
	go func() {
		_ = s.Serve(context.Background(), b, Client{Session: 3, User: `PC\it`, Admin: true})
		_ = b.Close()
		close(served)
	}()
	admin := &client{t: t, c: a, dec: wsl.NewDecoder(a)}
	if err := restart(t).Encode(a); err != nil {
		t.Fatal(err)
	}
	admin.readUntil("the service is busy")
	_ = a.Close()
	<-served
	close(hold)
	s.WaitReported(context.Background(), 10*time.Second)
	s.WaitReported(context.Background(), 10*time.Second)
	f.get(func() {
		if len(f.restarts) != 0 || f.links != 1 {
			t.Errorf("restarts = %v, %d links", f.restarts, f.links)
		}
	})

	// Begun.
	stop := make(chan struct{})
	f.get(func() { f.holdStop = stop })
	admin = newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if err := restart(t).Encode(admin.c); err != nil {
		t.Fatal(err)
	}
	if lines, code := admin.readUntil("restarting the distribution"); code != "" {
		t.Fatalf("restart: %s %q", code, lines)
	}
	eventually(t, "Restart", func() bool {
		in := false
		f.get(func() { in = f.stopping })
		return in
	})
	// Status does not count the link that is ending.
	if st := s.status(); !slices.Contains(st, "Distribution: not running") ||
		!slices.Contains(st, `Step: restarting the distribution, as PC\it asked`) {
		t.Errorf("status while restarting: %q", st)
	}
	_ = admin.c.Close()
	close(stop)
	eventually(t, "the second link", f.linksAtLeast(2))
	eventually(t, "the log in the distribution",
		fileHas(filepath.Join(f.lp.Run, "log"), `restarting the distribution: asked by PC\it`))
	if strings.Contains(logs.String(), "link: ") {
		t.Errorf("log:\n%s", logs)
	}
}

// When Restart fails, the link goes on, and the client hears why.
func TestServiceForcedRestartFails(t *testing.T) {
	f := newFake(t, baseConf)
	f.restartErr = errors.New("wsl.exe: access denied")
	s, _ := start(t, f)
	eventually(t, "the state", statusHas(s, "Jobs running: 0"))
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	lines, code := admin.send(restart(t))
	if code != "1" || lines[len(lines)-1] != "restarting the distribution: wsl.exe: access denied" {
		t.Errorf("restart: %s %q", code, lines)
	}
	logFile := filepath.Join(f.lp.Run, "log")
	eventually(t, "the log in the distribution", fileHas(logFile, `restarting the distribution: wsl.exe: access denied`))
	if !fileHas(logFile, `restarting the distribution: asked by PC\it`)() || fileHas(logFile, "while the distribution was down")() {
		data, _ := os.ReadFile(logFile) //nolint:gosec // a test's file
		t.Errorf("the distribution's log:\n%s", data)
	}
	f.get(func() {
		if f.links != 1 {
			t.Errorf("%d links", f.links)
		}
	})
	if !slices.Contains(s.status(), "Distribution: running") {
		t.Errorf("status: %q", s.status())
	}
}

// A restart while the link does not start says so; with -vm, only once the
// settings are read.
func TestServiceForcedRestartWhenDown(t *testing.T) {
	f := newFake(t, baseConf)
	f.prepareErr = errors.New("htc-fleet's registry: busy")
	s, _ := start(t, f)
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if lines, code := admin.send(restart(t, "-vm")); code != "1" || !strings.Contains(lines[0], "without -vm") {
		t.Errorf("restart -vm without settings: %s %q", code, lines)
	}
	if lines, code := admin.send(restart(t)); code != "1" || !strings.Contains(lines[0], "not known") {
		t.Errorf("restart: %s %q", code, lines)
	}
	lines, code := admin.send(restart(t, "-force"))
	if code != "1" || !slices.Contains(lines, "Stopped the distribution.") ||
		lines[len(lines)-1] != "Before that, the service could not run the distribution: htc-fleet's registry: busy. "+
			"It tries again now; htc-wsl status says how that goes." {
		t.Errorf("restart -force: %s %q", code, lines)
	}
	f.get(func() {
		if !slices.Equal(f.restarts, []bool{false}) {
			t.Errorf("restarts = %v", f.restarts)
		}
		f.prepareErr = nil
	})
	eventually(t, "the log in the distribution",
		fileHas(filepath.Join(f.lp.Run, "log"), `while the distribution was down: `))
	eventually(t, "the restart in it", fileHas(filepath.Join(f.lp.Run, "log"), `restarting the distribution: asked by PC\it`))
}

// After the uninstall, a restart is refused.
func TestServiceForcedRestartRemoved(t *testing.T) {
	f := newFake(t, baseConf)
	f.linkErr = errors.New("wsl.exe: no")
	s, _ := start(t, f)
	installer := newClient(t, s, Client{System: true})
	if _, code := installer.do(Uninstall); code != "0" {
		t.Fatalf("uninstall: %s", code)
	}
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if lines, code := admin.send(restart(t, "-force")); code != "1" || !slices.Contains(lines, "the distribution was removed, for the uninstall") {
		t.Errorf("restart after the uninstall: %s %q", code, lines)
	}
	f.get(func() {
		if len(f.restarts) != 0 {
			t.Errorf("restarts = %v", f.restarts)
		}
	})
}

const annSID = "S-1-5-21-1004336348-1177238915-682003330-1001"

// glanceOf asks the service for a client's Glance.
func (c *client) glance() glance.Glance {
	c.t.Helper()
	lines, code := c.do(Glance)
	if code != "0" || len(lines) != 1 {
		c.t.Fatalf("glance: %s %q", code, lines)
	}
	var g glance.Glance
	if err := json.Unmarshal([]byte(lines[0]), &g); err != nil {
		c.t.Fatalf("glance: %v: %s", err, lines[0])
	}
	return g
}

// A glance is htc-zygote's as the account that asks sees it, or the service's own
// while htc-zygote cannot say. Pause and resume are the screen's for anybody
// but administrators.
func TestServiceGlance(t *testing.T) {
	f := newFake(t, baseConf)
	f.prepareErr = errors.New("htc-fleet's registry: busy")
	s, logs := start(t, f)
	ann := newClient(t, s, Client{Session: 2, User: `PC\ann`, SID: annSID, Console: true})
	eventually(t, "the problem", func() bool { return ann.glance().Reason == "htc-fleet's registry: busy." })
	if g := ann.glance(); g.State != glance.NotWorking || g.Connected ||
		g.SwitchOff != "Lending cannot be paused or resumed until htc-zygote answers." {
		t.Errorf("before the distribution ran: %+v", g)
	}
	f.get(func() { f.prepareErr = nil })
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	eventually(t, "htc-zygote's glance", func() bool { return ann.glance().State == glance.Lending })
	if g := ann.glance(); g.Note != "htc-zygote glance" || !g.Connected || g.SwitchOff != "" {
		t.Errorf("%+v", g)
	}
	bob := newClient(t, s, Client{Session: 5, User: `PC\bob`, SID: "S-1-5-21-1-2-3-1002"})
	if g := bob.glance(); g.SwitchOff != "Only the person at this PC's screen may pause or resume lending." {
		t.Errorf("away from the screen: %+v", g)
	}
	if lines, code := bob.do("pause"); code != "2" || lines[0] != "only the person at this PC's screen may pause or resume lending" {
		t.Errorf("pause away from the screen: %s %q", code, lines)
	}
	if lines, code := ann.do("pause"); code != "0" || lines[0] != "ran htc-zygote pause -screen "+annSID {
		t.Errorf("pause at the screen: %s %q", code, lines)
	}
	admin := newClient(t, s, Client{Session: 7, User: `PC\it`, SID: "S-1-5-21-1-2-3-500", Admin: true})
	if lines, code := admin.do("resume"); code != "0" || lines[0] != "ran htc-zygote resume" {
		t.Errorf("an administrator's resume: %s %q", code, lines)
	}
	if !strings.Contains(logs.String(), `PC\ann asked to pause`) {
		t.Errorf("log:\n%s", logs)
	}

	// While htc-zygote cannot say, the glance keeps what it last said of the
	// fleet, and says so once in the log.
	f.get(func() { f.glanceFails = true })
	g := ann.glance()
	if g.State != glance.NotWorking || !g.Connected || g.MachinePage != "https://fleet.example.org/machines/h1" ||
		g.Reason != "htc-zygote in the distribution does not answer." || g.SwitchOff == "" {
		t.Errorf("htc-zygote silent: %+v", g)
	}
	ann.glance()
	if n := strings.Count(logs.String(), "htc-zygote does not say how the PC stands"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, logs)
	}
}

// One glance from htc-zygote serves everybody, each as their account sees
// it: the account at the screen that paused is not passed on.
func TestServiceGlanceShared(t *testing.T) {
	const bobSID = "S-1-5-21-1-2-3-1002"
	f := newFake(t, baseConf+"ZYGOTE_WSL_USERS_MAY_PAUSE = True\n")
	f.glanceSays = `{"service":"https://fleet.example.org","connected":true,"state":"paused","paused_by":"another-user",` +
		`"reason":"Paused by another user of this machine.","screen_pauser":"` + annSID + `"}`
	s, _ := start(t, f)
	s.Timing.Glance = time.Hour
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	glances := func() int {
		n := 0
		f.get(func() {
			for _, r := range f.ran {
				if len(r) > 1 && r[1] == "glance" {
					n++
				}
			}
		})
		return n
	}
	ann := newClient(t, s, Client{Session: 2, User: `PC\ann`, SID: annSID, Console: true})
	bob := newClient(t, s, Client{Session: 5, User: `PC\bob`, SID: bobSID})
	eventually(t, "htc-zygote's glance", func() bool { return ann.glance().State == glance.Paused })
	if g := ann.glance(); g.PausedBy != glance.PausedByYou || g.Reason != "Paused by you." || g.ScreenPauser != "" {
		t.Errorf("ann: %+v", g)
	}
	if g := bob.glance(); g.PausedBy != glance.PausedByOther || g.ScreenPauser != "" || g.SwitchOff == "" {
		t.Errorf("bob: %+v", g)
	}
	if n := glances(); n != 1 {
		t.Errorf("htc-zygote glance ran %d times", n)
	}
	// A resume has the next glance ask again.
	if _, code := ann.do("resume"); code != "0" {
		t.Fatalf("resume: %s", code)
	}
	f.get(func() { f.glanceSays = "" })
	if g := bob.glance(); g.State != glance.Lending {
		t.Errorf("after the resume: %+v", g)
	}
	if n := glances(); n != 2 {
		t.Errorf("htc-zygote glance ran %d times", n)
	}
}

// While a glance waits for htc-zygote, other glances wait for the same
// answer, and commands go on: a glance holds no client's command.
func TestServiceGlanceWaits(t *testing.T) {
	f := newFake(t, baseConf)
	hold := make(chan struct{})
	f.glanceHold = hold
	s, _ := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	ann := newClient(t, s, Client{Session: 2, User: `PC\ann`, SID: annSID, Console: true})
	bob := newClient(t, s, Client{Session: 5, User: `PC\bob`, SID: "S-1-5-21-1-2-3-1002"})
	answers := make(chan glance.Glance, 2)
	go func() { answers <- ann.glance() }()
	go func() { answers <- bob.glance() }()
	glances := func() int {
		n := 0
		f.get(func() {
			for _, r := range f.ran {
				if len(r) > 1 && r[1] == "glance" {
					n++
				}
			}
		})
		return n
	}
	eventually(t, "the glance asked", func() bool { return glances() == 1 })
	admin := newClient(t, s, Client{Session: 7, User: `PC\it`, Admin: true})
	if lines, code := admin.do("status"); code != "0" || slices.Contains(lines, "one command at a time") {
		t.Errorf("status while a glance waits: %s %q", code, lines)
	}
	if lines, code := admin.do("key"); code != "0" || lines[0] != "ran htc-zygote key" {
		t.Errorf("key while a glance waits: %s %q", code, lines)
	}
	close(hold)
	for range 2 {
		if g := <-answers; g.State != glance.Lending {
			t.Errorf("%+v", g)
		}
	}
	if n := glances(); n != 1 {
		t.Errorf("htc-zygote glance ran %d times", n)
	}
}

// The link is the package's before it starts, once per run of the service:
// what fails is logged, and the link that is there runs.
func TestServiceUpgradeLink(t *testing.T) {
	f := newFake(t, baseConf)
	f.upgradeErr = errors.New("wsl.exe: no")
	s, logs := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	f.get(func() {
		if f.upgrades != 1 || f.upgradeAt != 0 {
			t.Errorf("upgrades = %d, before link %d", f.upgrades, f.upgradeAt)
		}
		f.upgradeErr, f.upgraded = nil, true
	})
	if !strings.Contains(logs.String(), "keeping the distribution's htc-wsl-link, which may be older than htc-wsl: wsl.exe: no") {
		t.Errorf("log:\n%s", logs)
	}
	restartLink := func() {
		admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
		if _, code := admin.send(restart(t, "-force")); code != "0" {
			t.Fatalf("restart: %s", code)
		}
	}
	restartLink()
	eventually(t, "the upgrade", func() bool {
		n := 0
		f.get(func() { n = f.upgrades })
		return n == 2
	})
	eventually(t, "the log", func() bool {
		return strings.Contains(logs.String(), "replaced the distribution's htc-wsl-link with the package's")
	})
	f.get(func() {
		if f.upgradeAt != 1 {
			t.Errorf("upgraded after %d links", f.upgradeAt)
		}
	})
	eventually(t, "the next link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	restartLink()
	eventually(t, "the third link", func() bool {
		n := 0
		f.get(func() { n = f.links })
		return n == 3
	})
	f.get(func() {
		if f.upgrades != 2 {
			t.Errorf("checked the link %d times", f.upgrades)
		}
	})
}

// A failed check of the link is made again only after Timing.LinkRetry.
func TestServiceUpgradeLinkRetry(t *testing.T) {
	f := newFake(t, baseConf)
	f.upgradeErr = errors.New("wsl.exe: no")
	s := New(f, log.New(io.Discard, "", 0))
	s.Timing = Timing{Report: 10 * time.Millisecond, Reload: time.Hour, Backoff: time.Millisecond, MaxBackoff: time.Millisecond,
		Steady: time.Hour, Silent: time.Hour, DistressAt: time.Hour, DistressGap: time.Hour, Busy: 20 * time.Millisecond,
		LinkRetry: time.Hour}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if _, code := admin.send(restart(t, "-force")); code != "0" {
		t.Fatalf("restart: %s", code)
	}
	eventually(t, "the second link", func() bool {
		n := 0
		f.get(func() { n = f.links })
		return n == 2
	})
	f.get(func() {
		if f.upgrades != 1 {
			t.Errorf("checked the link %d times", f.upgrades)
		}
	})
}

// Uninstall and restart do not wait for the check of the link, which they
// stop.
func TestServiceUpgradeLinkInterrupted(t *testing.T) {
	f := newFake(t, baseConf)
	f.upgradeHold = true
	s, _ := start(t, f)
	waitCheck := func(n int) {
		t.Helper()
		eventually(t, "the check of the link", func() bool {
			got := 0
			f.get(func() { got = f.upgrades })
			return got == n
		})
	}
	waitCheck(1)
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if lines, code := admin.send(restart(t, "-force")); code != "0" {
		t.Fatalf("restart: %s %q", code, lines)
	}
	waitCheck(2)
	installer := newClient(t, s, Client{User: `NT AUTHORITY\SYSTEM`, Admin: true, System: true})
	if lines, code := installer.do(Uninstall); code != "0" || !slices.Contains(lines, "unregistered") {
		t.Fatalf("uninstall: %s %q", code, lines)
	}
	f.get(func() {
		if f.links != 0 || len(f.upgradeEnds) != 2 || !errors.Is(f.upgradeEnds[0], context.Canceled) {
			t.Errorf("links %d, checks ended by %v", f.links, f.upgradeEnds)
		}
	})
}

// Until the service knows the distribution's link to be the package's, only
// administrators pause and resume: an older link would do it as root.
func TestServiceScreenNeedsCurrentLink(t *testing.T) {
	f := newFake(t, baseConf+"ZYGOTE_WSL_USERS_MAY_PAUSE = True\n")
	f.upgradeErr = errors.New("wsl.exe: no")
	s, logs := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	ann := newClient(t, s, Client{Session: 2, User: `PC\ann`, SID: annSID, Console: true})
	lines, code := ann.do("pause")
	if code != "2" || len(lines) != 1 || !strings.Contains(lines[0], "htc-wsl-link") {
		t.Errorf("pause: %s %q", code, lines)
	}
	if g := ann.glance(); !strings.Contains(g.SwitchOff, "htc-wsl-link") {
		t.Errorf("glance: %+v", g)
	}
	if _, err := s.commandAs(t.Context(), "pause", annSID, func(string) {}); err == nil {
		t.Error("a command for the screen went to the link")
	}
	admin := newClient(t, s, Client{Session: 7, User: `PC\it`, Admin: true})
	if lines, code := admin.do("pause"); code != "0" || lines[0] != "ran htc-zygote pause" {
		t.Errorf("an administrator's pause: %s %q", code, lines)
	}
	f.get(func() {
		for _, r := range f.ran {
			if slices.Contains(r, "-screen") {
				t.Errorf("ran %q", r)
			}
		}
	})
	if !strings.Contains(logs.String(), `PC\ann asked to pause, and the service has yet to update`) {
		t.Errorf("log:\n%s", logs)
	}
}

// An htc-zygote too old for a glance or -screen: the glance comes from its
// status, and the person at the screen hears why they cannot pause.
func TestServiceOlderZygote(t *testing.T) {
	f := newFake(t, baseConf+"ZYGOTE_WSL_USERS_MAY_PAUSE = True\n")
	f.zygoteOld = true
	f.statusJSON = "{\n  \"service\": \"https://fleet.example.org\",\n  \"enrolled\": true,\n  \"host_id\": \"h1\",\n" +
		"  \"status\": {\n    \"owner_paused\": false\n  },\n  \"activity\": {\n    \"state\": \"working\"\n  }\n}"
	s, logs := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	ann := newClient(t, s, Client{Session: 2, User: `PC\ann`, SID: annSID, Console: true})
	g := ann.glance()
	if g.State != glance.Lending || g.Reason != "Running jobs for others." || !g.Connected ||
		g.MachinePage != "https://fleet.example.org/machines/h1" || !strings.Contains(g.Note, "older than htc-wsl") ||
		g.SwitchOff != sentence(olderZygoteSwitch) {
		t.Errorf("glance: %+v", g)
	}
	admin := newClient(t, s, Client{Session: 7, User: `PC\it`, Admin: true})
	if g := admin.glance(); g.SwitchOff != "" || g.State != glance.Lending {
		t.Errorf("an administrator's glance: %+v", g)
	}
	lines, code := ann.do("pause")
	if code == "0" || len(lines) != 1 || lines[0] != sentence(olderZygoteSwitch) {
		t.Errorf("pause: %s %q", code, lines)
	}
	if !strings.Contains(logs.String(), "PC\\ann asked to pause, and htc-zygote in the distribution is older") {
		t.Errorf("log:\n%s", logs)
	}
}

func TestOverviewGlance(t *testing.T) {
	for _, c := range []struct {
		json  string
		state string
		by    string
	}{
		{`{"enrolled":true,"status":{"owner_paused":true}}`, glance.Paused, glance.PausedByAdministrator},
		{`{"enrolled":true,"screen_pause":-1,"status":{"owner_paused":true}}`, glance.Paused, glance.PausedByOther},
		{`{"enrolled":false,"awaiting":{"host_id":"h1"}}`, glance.Waiting, ""},
		{`{"enrolled":false}`, glance.NotConnected, ""},
		{`{"enrolled":true,"revoked":true}`, glance.NotWorking, ""},
		{`{"enrolled":true,"docker_problem":"no docker"}`, glance.NotWorking, ""},
		{`{"enrolled":true}`, glance.Lending, ""},
	} {
		g, ok := overviewGlance([]string{"a warning", c.json})
		if !ok || g.State != c.state || g.PausedBy != c.by || g.Reason == "" {
			t.Errorf("%s: %+v", c.json, g)
		}
	}
	if _, ok := overviewGlance([]string{"htc-zygote: the agent is not running"}); ok {
		t.Error("read a glance from no status")
	}
}

// An older link or htc-zygote cannot answer a glance, and the glance says
// so.
func TestServiceGlanceOlder(t *testing.T) {
	for _, c := range []struct{ says, want string }{
		{"no such command: glance", "The distribution's htc-wsl-link is older than htc-wsl"},
		{`htc-zygote: there is no command "glance"`, "htc-zygote in the distribution is older than htc-wsl"},
	} {
		if got := silence(c.says); !strings.HasPrefix(sentence(got), c.want) {
			t.Errorf("%q: %q", c.says, got)
		}
	}
	if got := silence("htc-zygote: the agent is not running"); got != "" {
		t.Errorf("%q", got)
	}
	g := ownGlance(nil, nil, serviceView{running: true, silent: silence("no such command: glance")})
	if !strings.HasPrefix(g.Reason, "The distribution's htc-wsl-link is older") {
		t.Errorf("%+v", g)
	}
}

func TestOwnGlance(t *testing.T) {
	last := &glance.Glance{Service: "https://fleet.test", Connected: true, State: glance.Paused, PausedBy: glance.PausedByYou,
		MachinePage: "https://fleet.test/machines/h1", Reason: "Paused by you."}
	settings := &wsl.Settings{URL: "https://fleet.example.org"}
	for _, c := range []struct {
		name string
		last *glance.Glance
		v    serviceView
		want glance.Glance
	}{
		{"importing", nil, serviceView{step: "importing the distribution, which takes a few minutes"},
			glance.Glance{Service: "https://fleet.example.org", State: glance.NotWorking,
				Reason: "The distribution is not running: importing the distribution, which takes a few minutes."}},
		{"advice", nil, serviceView{step: "trying again at 10:00:00", problem: "WSL is not installed for every account", advice: "install WSL for every account"},
			glance.Glance{Service: "https://fleet.example.org", State: glance.NotWorking,
				Reason: "WSL is not installed for every account.", Note: "What to do: install WSL for every account."}},
		{"down after connecting", last, serviceView{},
			glance.Glance{Service: "https://fleet.test", Connected: true, MachinePage: "https://fleet.test/machines/h1",
				State: glance.NotWorking, Reason: "The distribution is not running."}},
		{"htc-zygote not installed", last, serviceView{running: true, problem: "installing htc-zygote: exit 1"},
			glance.Glance{Service: "https://fleet.test", Connected: true, MachinePage: "https://fleet.test/machines/h1",
				State: glance.NotWorking, Reason: "Installing htc-zygote: exit 1."}},
		{"settings not read yet", nil, serviceView{running: true},
			glance.Glance{State: glance.NotWorking, Reason: "htc-zygote in the distribution does not answer."}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := settings
			if c.name == "settings not read yet" {
				st = nil
			}
			if got := ownGlance(c.last, st, c.v); got != c.want {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestParseGlance(t *testing.T) {
	for _, c := range []struct {
		lines []string
		ok    bool
	}{
		{nil, false},
		{[]string{`{"state":"lending","reason":"Ready."}`}, true},
		{[]string{"htc-zygote: warning: something", `{"state":"paused","reason":"Paused by you."}`}, true},
		{[]string{"no such command: glance"}, false},
		{[]string{`{"reason":"no state"}`}, false},
	} {
		if _, ok := parseGlance(c.lines); ok != c.ok {
			t.Errorf("parseGlance(%q) = %v", c.lines, ok)
		}
	}
}

// An owner who cannot be seen is neither here nor away: the log, the
// distribution's log and status say which session cannot be seen, and the
// report says so for the link.
func TestServiceOwnerUnseen(t *testing.T) {
	f := newFake(t, baseConf)
	const why = `the session of PC\alice does not report its input`
	f.owner = &wsl.Owner{IdleSeconds: -1, Load: 0.25, Sessions: 1, Unseen: why}
	s, logs := start(t, f)
	eventually(t, "the owner", fileHas(filepath.Join(f.lp.Run, "owner"), "OwnerUnseenReason = "+why))
	if !fileHas(filepath.Join(f.lp.Run, "owner"), "OwnerIdleSeconds = undefined")() {
		t.Error("the owner's idle time is known")
	}
	const line = "whether the owner is here cannot be seen, so no job runs: " + why
	eventually(t, "the log in the distribution", fileHas(filepath.Join(f.lp.Run, "log"), line))
	if strings.Contains(logs.String(), "the owner is here:") || strings.Contains(logs.String(), "the owner is away") {
		t.Errorf("log:\n%s", logs)
	}
	c := newClient(t, s, Client{})
	eventually(t, "status", func() bool {
		lines, _ := c.do("status")
		return slices.Contains(lines, "Owner: cannot be seen ("+why+")")
	})
}

// Note says a line once, then again only after Timing.Repeat, with how many
// times it left it out; another line is said at once.
func TestNotesLeaveOutRepeats(t *testing.T) {
	var n notes
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	const every = 30 * time.Minute
	const failed = "starting the helper in session 2, of PC\\alice: WTSQueryUserToken: Access is denied."
	for _, c := range []struct {
		line string
		at   time.Duration
		want string
		ok   bool
	}{
		{failed, 0, failed, true},
		{failed, 5 * time.Second, "", false},
		{"started the helper in session 3, of PC\\bob", 6 * time.Second, "started the helper in session 3, of PC\\bob", true},
		{failed, 10 * time.Second, "", false},
		{failed, 29 * time.Minute, "", false},
		{failed, 30 * time.Minute, failed + " (3 more times since 12:00:00 UTC)", true},
		{failed, 31 * time.Minute, "", false},
		// A line not said for twice Repeat is forgotten, with what was left out.
		{failed, 2 * time.Hour, failed, true},
	} {
		got, ok := n.pass(c.line, t0.Add(c.at), every)
		if got != c.want || ok != c.ok {
			t.Errorf("at %v: %q, %v; want %q, %v", c.at, got, ok, c.want, c.ok)
		}
	}
	if len(n) != 1 {
		t.Errorf("kept %d lines", len(n))
	}
	// Without Repeat, every line is said.
	var all notes
	for range 2 {
		if _, ok := all.pass(failed, t0, 0); !ok {
			t.Error("left out a line without Repeat")
		}
	}
}

// Note logs here and passes the line on, leaving out repeats.
func TestServiceNote(t *testing.T) {
	logs := &logBuffer{}
	s := New(newFake(t, baseConf), log.New(logs, "", 0))
	for range 3 {
		s.Note("reading the sessions: %v", "WTSEnumerateSessions: failed")
	}
	if got := strings.Count(logs.String(), "reading the sessions: WTSEnumerateSessions: failed"); got != 1 {
		t.Errorf("logged %d times:\n%s", got, logs)
	}
	s.mu.Lock()
	backlog := slices.Clone(s.backlog)
	s.mu.Unlock()
	if len(backlog) != 1 || !strings.HasSuffix(backlog[0], " reading the sessions: WTSEnumerateSessions: failed") {
		t.Errorf("kept for the link: %q", backlog)
	}
}
