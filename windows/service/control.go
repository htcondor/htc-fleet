package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

// What the people who use htc-wsl send the service, over its pipe.
const (
	KindInput   = "input"   // a session's helper: IdleMs, and FullScreen if it can tell
	KindControl = "control" // htc-wsl's commands: Command
)

// Client is who is on the other end of the pipe.
type Client struct {
	Session uint32
	User    string
	SID     string // the account's
	Admin   bool   // a member of the administrators, elevated
	System  bool   // LocalSystem: the installer
	// Console is whether the client runs in the session at the PC's screen:
	// Windows' active console session.
	Console bool
}

// Uninstall is the installer's command, before it stops the service: the
// link stops for good, and htc-zygote leaves the fleet, and the distribution
// goes, from the service.
const Uninstall = "uninstall"

// Restart is the administrators' command that stops the distribution and
// starts it again.
const Restart = "restart"

// Glance is the command that answers how the PC stands for the person who
// asks, as JSON on one line: the tray icon asks it.
const Glance = "glance"

// Controls are the commands that people may give, and whether only
// administrators may.
var Controls = []string{"status", "pause", "resume", "enroll", "key", "logs", Restart, Glance}

// Allowed says whether a client may give a command. Administrators pause
// and resume as root does; anybody else only at the PC's screen, as the
// person there, while the settings let them.
func Allowed(command string, c Client, s *wsl.Settings) bool {
	switch command {
	case "status", Glance:
		return true
	case "pause", "resume":
		return switchRefusal(c, s) == ""
	case "enroll", "key", "logs", Restart:
		return c.Admin
	case Uninstall:
		return c.System
	}
	return false
}

// Serve answers one client of the pipe until it hangs up.
func (s *Service) Serve(ctx context.Context, rw io.ReadWriter, c Client) error {
	var mu sync.Mutex
	send := func(r *wsl.Report) error {
		mu.Lock()
		defer mu.Unlock()
		return r.Encode(rw)
	}
	// A command stops when its client hangs up.
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	var busy atomic.Bool
	defer func() {
		cancel()
		running.Wait()
	}()
	dec := wsl.NewDecoder(rw)
	for {
		r, err := dec.Decode()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch r.Kind {
		case KindInput:
			v, _ := r.Get("IdleMs")
			ms, err := strconv.ParseUint(v, 10, 32)
			if err != nil {
				return fmt.Errorf("an input report with IdleMs = %q", v)
			}
			in := wsl.HelperReport{Idle: time.Duration(ms) * time.Millisecond}
			if v, ok := r.Get("FullScreen"); ok {
				in.FullScreen, in.FullScreenKnown = v == "True", v == "True" || v == "False"
			}
			s.P.Input(c.Session, in)
		case KindControl:
			if !busy.CompareAndSwap(false, true) {
				_ = send(wsl.NewReport(wsl.KindResult).Set("Line", "one command at a time").Set("Exit", "2"))
				continue
			}
			running.Go(func() {
				line := func(l string) { _ = send(wsl.NewReport(wsl.KindResult).Set("Line", l)) }
				code := s.control(ctx, r, c, line)
				busy.Store(false)
				_ = send(wsl.NewReport(wsl.KindResult).Set("Exit", strconv.Itoa(code)))
			})
		default:
			return fmt.Errorf("a report of kind %q", r.Kind)
		}
	}
}

// control carries out one command.
func (s *Service) control(ctx context.Context, r *wsl.Report, c Client, line func(string)) int {
	name, _ := r.Get("Command")
	s.mu.Lock()
	settings := s.settings
	s.mu.Unlock()
	if !Allowed(name, c, settings) {
		if name == Uninstall {
			s.logf("%s asked to remove the distribution, and only LocalSystem may", who(c))
			line(fmt.Sprintf("only LocalSystem may do that; this client is %s, in session %d", who(c), c.Session))
			return 2
		}
		switch name {
		case "pause", "resume":
			line(switchRefusal(c, settings))
		case Restart:
			line("only administrators may restart the distribution: run htc-wsl restart in a terminal started with Run as administrator")
		default:
			line(fmt.Sprintf("%q: only administrators may do that, or there is no such command", name))
		}
		return 2
	}
	screen := ""
	switch name {
	case Glance:
		g := s.glanceFor(ctx, c, settings)
		text, err := json.Marshal(g)
		if err != nil {
			line(err.Error())
			return 1
		}
		line(string(text))
		return 0
	case "pause", "resume":
		if !c.Admin {
			// As the person at the screen, whose pause is their own, which
			// only the package's link passes on.
			if refusal := s.linkRefusal(); refusal != "" {
				s.logf("%s asked to %s, and %s", who(c), name, refusal)
				line(sentence(refusal))
				return 2
			}
			screen = c.SID
		}
	case Uninstall:
		s.logf("%s asked to remove the distribution, to uninstall", who(c))
		return s.uninstall(ctx, line)
	case Restart:
		vm, _ := r.Get("VM")
		force, _ := r.Get("Force")
		return s.restartCommand(ctx, c, settings, vm == "true", force == "true", line)
	case "logs":
		lines, err := s.P.Logs()
		for _, l := range lines {
			line(l)
		}
		if err != nil {
			line(err.Error())
			return 1
		}
		return 0
	case "status":
		for _, l := range s.status() {
			line(l)
		}
		if settings != nil {
			line("Settings:")
			for l := range strings.SplitSeq(strings.TrimSpace(settings.Text()), "\n") {
				line("  " + l)
			}
		}
	case "enroll":
		url := ""
		if settings != nil {
			url = settings.URL
		}
		inner := line
		line = func(l string) { inner(OnlyFleetd(l, url)) }
	}
	if name != "status" {
		s.logf("%s asked to %s", who(c), name)
	}
	// What htc-zygote tells people to run goes through htc-wsl here.
	out := func(l string) { line(strings.ReplaceAll(l, "sudo htc-zygote ", "htc-wsl ")) }
	var held []string
	if screen != "" {
		// Held until it is known whether htc-zygote took the screen.
		out = func(l string) { held = append(held, l) }
	}
	code, err := s.commandAs(ctx, name, screen, out)
	if name == "pause" || name == "resume" {
		s.glanceOutdated()
	}
	if screen != "" {
		if code != 0 && slices.ContainsFunc(held, func(l string) bool { return strings.Contains(l, noScreenFlag) }) {
			s.logf("%s asked to %s, and %s", who(c), name, olderZygoteSwitch)
			line(sentence(olderZygoteSwitch))
			return code
		}
		for _, l := range held {
			line(strings.ReplaceAll(l, "sudo htc-zygote ", "htc-wsl "))
		}
	}
	if err != nil {
		line(err.Error())
		return 1
	}
	return code
}

// noScreenFlag is what an htc-zygote older than -screen says of it.
const noScreenFlag = "flag provided but not defined: -screen"

// RestartHelp is the help of "htc-wsl restart".
const RestartHelp = `usage: htc-wsl restart [-vm] [-force]

Stops the htc-fleet distribution and starts it again, for a PC whose
htc-zygote is stuck; Windows keeps running. htc-zygote restarts with the
distribution, and the containers that run in it stop. Only administrators
may, in a terminal started with Run as administrator.

  -vm     also restart WSL's virtual machine, which only htc-fleet uses;
          this waits for WSL to stop the idle machine
  -force  restart even though jobs run, or may, which stops them
`

// RestartRequest is what "htc-wsl restart" sends the service, from its
// arguments. Its errors, and the help, go to out.
func RestartRequest(args []string, out io.Writer) (*wsl.Report, error) {
	fs := flag.NewFlagSet("htc-wsl restart", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Usage = func() { _, _ = fmt.Fprint(out, RestartHelp) }
	vm := fs.Bool("vm", false, "")
	force := fs.Bool("force", false, "")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		err := fmt.Errorf("%q: restart takes no arguments but -vm and -force", fs.Arg(0))
		_, _ = fmt.Fprintln(out, err)
		fs.Usage()
		return nil, err
	}
	return wsl.NewReport(KindControl).Set("Command", Restart).
		Set("VM", strconv.FormatBool(*vm)).Set("Force", strconv.FormatBool(*force)), nil
}

// restartCommand has Run restart the distribution, and with vm WSL's
// virtual machine, and waits for it. Without force it refuses while jobs
// run, or while that is not known. Hanging up drops a request that Run has
// not begun; a restart that has begun goes on.
func (s *Service) restartCommand(ctx context.Context, c Client, settings *wsl.Settings, vm, force bool, line func(string)) int {
	what := "the distribution"
	if vm {
		if settings == nil {
			line("the settings have not been read yet, so WSL's virtual machine cannot be restarted; htc-wsl restart without -vm restarts the distribution")
			return 1
		}
		what = "the distribution and WSL's virtual machine"
	}
	if refusal := s.jobsRefusal(); refusal != "" && !force {
		line(refusal)
		return 1
	}
	if vm && settings.VMIdleTimeout >= 0 {
		line(fmt.Sprintf("WSL stops its virtual machine once it has been idle for %v (%s), and this waits for that",
			time.Duration(settings.VMIdleTimeout)*time.Millisecond, wsl.KnobVMIdleTimeout))
	}
	req := restartRequest{ctx: ctx, vm: vm, force: force, by: who(c), started: make(chan struct{}),
		done: make(chan restartResult, 1)}
	busy := time.NewTimer(s.Timing.Busy)
	defer busy.Stop()
	for sent := false; !sent; {
		select {
		case s.restart <- req:
			sent = true
		case <-busy.C:
			s.mu.Lock()
			step := s.step
			s.mu.Unlock()
			if step != "" {
				step = " (" + step + ")"
			}
			line("the service is busy" + step + ", and restarts " + what + " once it is done")
		case <-ctx.Done():
			return 1
		}
	}
	var res restartResult
	for started, got := req.started, false; !got; {
		select {
		case <-started:
			line("restarting " + what)
			started = nil
		case res = <-req.done:
			got = true
			select {
			case <-started:
				line("restarting " + what)
			default:
			}
		case <-ctx.Done():
			return 1
		}
	}
	if res.err != nil {
		line(res.err.Error())
		return 1
	}
	done := "Stopped " + what
	if vm && !res.vmStopped {
		done = "Stopped the distribution, and waited for WSL to stop its idle virtual machine; whether it did cannot be seen from here, and one that started with a longer " +
			wsl.KnobVMIdleTimeout + ", or -1, still runs"
	}
	if res.failed != nil {
		line(done + ".")
		line(fmt.Sprintf("Before that, the service could not run the distribution: %v. It tries again now; htc-wsl status says how that goes.", res.failed))
		return 1
	}
	line(done + "; the service starts it again, and htc-zygote with it. htc-wsl status says when it runs.")
	return 0
}

func who(c Client) string {
	if c.User == "" {
		return fmt.Sprintf("session %d", c.Session)
	}
	return c.User
}

// status is the service's own part of "htc-wsl status".
func (s *Service) status() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	if s.conn == nil {
		out = append(out, "Distribution: not running")
		if s.step != "" {
			out = append(out, "Step: "+s.step)
		}
		if s.lastErr != "" {
			out = append(out, "Problem: "+s.lastErr)
		}
		if s.advice != "" {
			out = append(out, "What to do: "+s.advice)
		}
	} else {
		out = append(out, "Distribution: running")
		if s.state.known {
			out = append(out, fmt.Sprintf("Jobs running: %d", s.state.jobs))
			if s.state.problem != "" {
				out = append(out, "Problem: "+s.state.problem)
			}
		}
	}
	switch {
	case !s.known:
	case s.reason == "" && s.unseen != "":
		out = append(out, "Owner: cannot be seen ("+s.unseen+")")
	case s.reason == "":
		out = append(out, "Owner: away")
	default:
		out = append(out, "Owner: here ("+s.reason+")")
	}
	if s.known {
		out = append(out, gpuStatus(s.gpu)...)
	}
	if s.vmStale || s.state.known && !s.state.wslConfCurrent {
		out = append(out, "Restart: waiting for jobs to finish, for new settings")
	}
	return out
}

// gpuStatus is the owner's use of the GPU, for "htc-wsl status".
func gpuStatus(g wsl.GPU) []string {
	switch {
	case !g.Lent:
		return []string{"GPU: not lent (" + g.Reason + ")"}
	case !g.OK:
		return []string{"GPU: lent; whether the owner uses it cannot be told (" + g.Reason + ")"}
	}
	out := []string{fmt.Sprintf("GPU: lent; the owner last used it %s ago", time.Duration(g.IdleSeconds)*time.Second)}
	if g.FullScreen {
		out = append(out, "  A program is full screen")
	}
	return append(out,
		fmt.Sprintf("  Owner's load: %.2f over a minute, %.2f at most (%s); video %.2f", g.Load, g.LoadPeak,
			cmp.Or(g.Engine, "no engine"), g.VideoLoad),
		fmt.Sprintf("  Memory: the owner's %d MB, the jobs' %d MB, of %d MB", g.MemoryMB, g.FleetMemoryMB, g.TotalMemoryMB),
		fmt.Sprintf("  Jobs' load: %.2f", g.FleetLoad))
}

var urlRE = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// OnlyFleetd hides, in what "htc-zygote enroll" prints, any address that is
// not under FLEETD_URL.
func OnlyFleetd(line, fleetd string) string {
	prefix := strings.TrimRight(fleetd, "/")
	return urlRE.ReplaceAllStringFunc(line, func(u string) string {
		if prefix != "" && (u == prefix || strings.HasPrefix(u, prefix+"/") || strings.HasPrefix(u, prefix+"?")) {
			return u
		}
		return "(an address not under FLEETD_URL)"
	})
}
