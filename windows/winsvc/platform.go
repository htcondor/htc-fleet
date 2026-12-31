//go:build windows

package winsvc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/mldsa"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/release"
	"github.com/htcondor/htc-fleet/windows/service"
	"github.com/htcondor/htc-fleet/windows/wsl"
)

// Platform is Windows, for package service.
type Platform struct {
	P   Paths
	Log *log.Logger
	Key *mldsa.PrivateKey
	// Note logs what the owner's sessions and their helpers do, and passes
	// it on to fleetd, leaving out a line that recurs: service.Service's
	// Note. NewPlatform sets it to Log's, which only logs here.
	Note func(format string, args ...any)

	tracker *tracker
	power   *powerRequest
	vm      *vmFinder
	gpu     *gpuSampler

	mu       sync.Mutex
	session  *Session
	settings *wsl.Settings
	load     loadMeter
	metered  string // what was last logged of the network's cost
	vmSaid   string // what was last logged of finding the virtual machine
	link     rootLink
}

// rootLink is the link that UpgradeLink last read from the root file
// system, and which version of that file it was.
type rootLink struct {
	size    int64
	modTime time.Time
	data    []byte
}

var _ service.Platform = (*Platform)(nil)

// NewPlatform makes the platform.
func NewPlatform(p Paths, logger *log.Logger, key *mldsa.PrivateKey) (*Platform, error) {
	power, err := newPowerRequest("Jobs run in the htc-fleet WSL distribution")
	if err != nil {
		return nil, err
	}
	w := &Platform{P: p, Log: logger, Key: key, Note: logger.Printf, tracker: newTracker(), power: power, vm: &vmFinder{p: p}}
	w.gpu = &gpuSampler{log: logger.Printf, vm: w.vm, tracker: w.tracker}
	return w, nil
}

// Close logs htc-fleet off and ends the helpers and the GPU's sampling.
func (w *Platform) Close() {
	w.gpu.halt()
	w.tracker.stopHelpers()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.session != nil {
		w.session.Close()
		w.session = nil
	}
}

// Settings reads the settings.
func (w *Platform) Settings() (*wsl.Settings, error) { return wsl.Load(w.P.Places()) }

// Places are where the settings are.
func (w *Platform) Places() wsl.Places { return w.P.Places() }

// vmStaleFile marks .wslconfig as changed since WSL's virtual machine last
// started.
func (w *Platform) vmStaleFile() string { return filepath.Join(w.P.State, "wslconfig-changed") }

// logon logs htc-fleet on, once.
func (w *Platform) logon() (*Session, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.session == nil {
		s, err := Logon(w.P)
		if err != nil {
			return nil, fmt.Errorf("logging htc-fleet on: %w", err)
		}
		w.session = s
	}
	return w.session, nil
}

// Prepare writes .wslconfig and registers the distribution if it is not.
func (w *Platform) Prepare(ctx context.Context, s *wsl.Settings, step func(string)) (bool, error) {
	w.mu.Lock()
	w.settings = s
	w.mu.Unlock()
	sess, err := w.logon()
	if err != nil {
		return false, err
	}
	total, err := totalMemoryMB()
	if err != nil {
		return false, err
	}
	changed, err := sess.WriteWSLConfig(wsl.VMConfig(s, total))
	if err != nil {
		return false, fmt.Errorf("writing .wslconfig: %w", err)
	}
	if changed {
		if err := os.WriteFile(w.vmStaleFile(), nil, 0o600); err != nil {
			return false, err
		}
	}
	registered, err := sess.Registered(ctx)
	if err != nil {
		return false, err
	}
	if !registered {
		step("importing the distribution, which takes a few minutes")
		if err := w.importDistribution(ctx, sess); err != nil {
			return false, err
		}
		step("setting up the distribution")
		if err := sess.Configure(ctx); err != nil {
			return false, fmt.Errorf("configuring the distribution: %w", err)
		}
	}
	_, err = os.Stat(w.vmStaleFile())
	return err == nil, nil
}

// conn is wsl.exe running the link.
type conn struct {
	io.Reader
	io.WriteCloser
	cmd *exec.Cmd
}

func (c *conn) Wait() error { return c.cmd.Wait() }

// Link runs the link: wsl.exe, as htc-fleet, runs htc-wsl-link as root in
// the distribution.
func (w *Platform) Link(ctx context.Context) (service.Conn, error) {
	sess, err := w.logon()
	if err != nil {
		return nil, err
	}
	cmd, err := sess.Command(ctx, wslExe(), "--distribution", wsl.Distribution, "--user", "root", "--exec", wsl.LinkProgram)
	if err != nil {
		return nil, err
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if line := strings.TrimSpace(strings.ReplaceAll(sc.Text(), "\x00", "")); line != "" {
				w.Log.Printf("wsl.exe: %s", line)
			}
		}
	}()
	return &conn{Reader: out, WriteCloser: in, cmd: cmd}, nil
}

// UpgradeLink installs the link of the package's root file system in the
// distribution, unless the distribution has it: wsl.exe, as htc-fleet, runs
// a shell script as root that takes the link on its standard input.
func (w *Platform) UpgradeLink(ctx context.Context) (bool, error) {
	data, err := w.rootLink(ctx)
	if err != nil {
		return false, fmt.Errorf("%s: %w", w.P.RootFS, err)
	}
	sess, err := w.logon()
	if err != nil {
		return false, err
	}
	cmd, err := sess.Command(ctx, wslExe(), wsl.UpgradeLinkArgs(wsl.Digest(data))...)
	if err != nil {
		return false, err
	}
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.CombinedOutput()
	return wsl.UpgradedLink(string(out), err)
}

// rootLink is the link in the root file system, read again only once the
// file has changed: reading it decompresses most of the file.
func (w *Platform) rootLink(ctx context.Context) ([]byte, error) {
	f, err := os.Open(w.P.RootFS)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	l := w.link
	w.mu.Unlock()
	if l.data != nil && l.size == info.Size() && l.modTime.Equal(info.ModTime()) {
		return l.data, nil
	}
	data, err := wsl.ReadLink(ctx, f)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.link = rootLink{size: info.Size(), modTime: info.ModTime(), data: data}
	w.mu.Unlock()
	return data, nil
}

// Unregister has htc-zygote leave the fleet, and removes the distribution
// and stops WSL's virtual machine, as htc-fleet.
func (w *Platform) Unregister(ctx context.Context, line func(string)) error {
	sess, err := w.logon()
	if err != nil {
		return err
	}
	say := func(format string, args ...any) {
		l := fmt.Sprintf(format, args...)
		w.Log.Print(l)
		line(l)
	}
	err = sess.unregister(ctx, say)
	if err != nil {
		say("%s", sess.where())
	}
	return err
}

// Restart stops the distribution. For the virtual machine, it then waits for
// WSL to stop the machine once idle, which only stops htc-fleet's, and which
// it cannot see; with ZYGOTE_WSL_VM_IDLE_TIMEOUT at -1 it runs wsl --shutdown
// as htc-fleet, and says that the machine stopped.
func (w *Platform) Restart(ctx context.Context, vm bool) (bool, error) {
	sess, err := w.logon()
	if err != nil {
		return false, err
	}
	if _, err := sess.WSL(ctx, "--terminate", wsl.Distribution); err != nil {
		return false, err
	}
	if !vm {
		return false, nil
	}
	w.mu.Lock()
	idle := w.settings.VMIdleTimeout
	w.mu.Unlock()
	if idle < 0 {
		if _, err := sess.WSL(ctx, "--shutdown"); err != nil {
			return false, err
		}
		return true, nil
	}
	t := time.NewTimer(time.Duration(idle)*time.Millisecond + 15*time.Second)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-t.C:
	}
	return false, nil
}

// VMCurrent removes the mark that .wslconfig changed since WSL's virtual
// machine started.
func (w *Platform) VMCurrent() error {
	if err := os.Remove(w.vmStaleFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Owner is who uses the PC now.
func (w *Platform) Owner(s *wsl.Settings) wsl.Owner {
	now := time.Now()
	sessions, err := w.tracker.refresh(now)
	if err != nil {
		w.Note("reading the sessions: %v", err)
		return wsl.Owner{IdleSeconds: -1, Load: -1, Unseen: "the sessions cannot be read"}
	}
	w.tracker.startHelpers(w.Note)
	battery, err := onBattery()
	if err != nil {
		battery = true // as if on battery: jobs stay off unless the setting allows them
	}
	metered, err := networkMetered()
	said := fmt.Sprintf("the network is metered: %v", metered)
	if err != nil {
		metered = false
		said = fmt.Sprintf("whether the network is metered cannot be told, so it counts as not metered: %v", err)
	}
	_, vm := w.vm.find()
	w.mu.Lock()
	load := w.load.measure(now, vm)
	if said != w.metered {
		w.metered = said
		w.Log.Print(said)
	}
	if vm.Problem != w.vmSaid {
		w.vmSaid = vm.Problem
		if vm.Problem == "" {
			w.Log.Print("found the virtual machine's processes")
		} else {
			w.Log.Printf("the virtual machine's processes are not known, so the owner's load leaves out every WSL machine's: %s", vm.Problem)
		}
	}
	w.mu.Unlock()
	w.tracker.mu.Lock()
	leaving := w.tracker.leaving
	w.tracker.mu.Unlock()
	boot := now.Add(-time.Duration(tickCount64()) * time.Millisecond) //nolint:gosec // milliseconds since boot fit
	o := wsl.Decide(wsl.Inputs{Now: now, Boot: boot, Sessions: sessions, Load: load, Battery: battery, Metered: metered, Leaving: leaving}, s)
	o.GPU = w.gpu.report(s.GPU, now)
	return o
}

// Leaving marks Windows as shutting down.
func (w *Platform) Leaving() {
	w.tracker.mu.Lock()
	w.tracker.leaving = true
	w.tracker.mu.Unlock()
}

// Input is a helper's report.
func (w *Platform) Input(session uint32, r wsl.HelperReport) {
	if !w.tracker.input(session, r, time.Now()) {
		w.Note("a helper in session %d reports, but that session is not one with a user that the service follows", session)
	}
}

// Host is Windows' networks.
func (w *Platform) Host() (wsl.Host, error) { return readHost() }

// Machine is what Windows knows of the PC.
func (w *Platform) Machine() wsl.Machine {
	return readMachine(release.FormatPublicKey(w.Key.PublicKey()))
}

// KeepAwake keeps Windows from sleeping while on is true.
func (w *Platform) KeepAwake(on bool) {
	if err := w.power.hold(on); err != nil {
		w.Log.Printf("keeping Windows awake: %v", err)
	}
}

// Logs is the end of the service's log.
func (w *Platform) Logs() ([]string, error) { return tail(w.P.Log, 200) }

// tail is the last n lines of a file.
func tail(path string, n int) ([]string, error) {
	f, err := os.Open(path) //nolint:gosec // the service's log
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err == nil && info.Size() > 1<<20 {
		if _, err := f.Seek(-1<<20, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return lines, sc.Err()
}
