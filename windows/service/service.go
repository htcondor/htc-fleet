// Package service is the part of the htc-wsl service that does not call
// Windows: it keeps the link to the distribution running, sends it the
// owner's and the host's reports, restarts the distribution when its
// settings changed and no job runs, and answers the people who use htc-wsl.
// Package winsvc gives it Windows.
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/internal/glance"
	"github.com/htcondor/htc-fleet/windows/wsl"
)

// Conn is a running link: its standard input and output.
type Conn interface {
	io.Reader
	io.WriteCloser
	// Wait waits for the link to end, after Close or when it fails.
	Wait() error
}

// Platform is what the service needs from Windows.
type Platform interface {
	// Settings reads the settings.
	Settings() (*wsl.Settings, error)
	// Prepare readies the distribution to start under these settings:
	// htc-fleet, .wslconfig and the registration. It says whether the
	// virtual machine must restart to take up its settings, and passes
	// step what it is doing while that takes long, for "htc-wsl status".
	Prepare(ctx context.Context, s *wsl.Settings, step func(string)) (vmStale bool, err error)
	// Link starts the link. It ends when ctx ends.
	Link(ctx context.Context) (Conn, error)
	// Restart stops the distribution, and WSL's virtual machine too when vm
	// is true, so that it starts again with its new settings. It says
	// whether it knows that the virtual machine stopped.
	Restart(ctx context.Context, vm bool) (vmStopped bool, err error)
	// VMCurrent records that WSL's virtual machine has restarted since its
	// settings changed.
	VMCurrent() error
	// Places are where the settings are.
	Places() wsl.Places
	// Owner is who uses the PC now.
	Owner(s *wsl.Settings) wsl.Owner
	// Input is a session's helper telling how long its user has been idle,
	// and whether it shows a program full screen.
	Input(session uint32, r wsl.HelperReport)
	// Host is Windows' networks.
	Host() (wsl.Host, error)
	// Machine is what Windows knows of the PC.
	Machine() wsl.Machine
	// KeepAwake keeps Windows from sleeping while on is true.
	KeepAwake(on bool)
	// Logs is the end of the service's log.
	Logs() ([]string, error)
	// Unregister has htc-zygote leave the fleet, and removes the
	// distribution and stops WSL's virtual machine. The link does not run.
	Unregister(ctx context.Context, line func(string)) error
	// UpgradeLink installs the package's link in the distribution, if the
	// distribution has another, and says whether it did. The link does not
	// run; the distribution keeps running.
	UpgradeLink(ctx context.Context) (bool, error)
}

// Timing of the service. Tests shorten it.
type Timing struct {
	Report      time.Duration // how often the owner's and the host's reports go out
	Reload      time.Duration // how often the settings are read again
	Backoff     time.Duration // the first wait before starting a failed link again
	MaxBackoff  time.Duration
	Steady      time.Duration // a link that spoke for this long resets the wait
	Silent      time.Duration // a link that says nothing for this long is ended
	DistressAt  time.Duration // how long the link must be down before fleetd hears of it
	DistressGap time.Duration // the least time between two reports to fleetd
	Busy        time.Duration // how long a restart waits for Run before saying that it is busy
	Glance      time.Duration // how long htc-zygote's glance answers everybody before it is asked again
	LinkRetry   time.Duration // how long after a failed check of the distribution's link it is checked again
	Repeat      time.Duration // how long Note leaves out a line it said; 0 leaves out none
}

// DefaultTiming is the service's.
var DefaultTiming = Timing{
	Report: 5 * time.Second, Reload: 30 * time.Second,
	Backoff: 5 * time.Second, MaxBackoff: 5 * time.Minute, Steady: 2 * time.Minute, Silent: 5 * time.Minute,
	DistressAt: 15 * time.Minute, DistressGap: 6 * time.Hour, Busy: 5 * time.Second, Glance: 3 * time.Second,
	LinkRetry: 10 * time.Minute, Repeat: 30 * time.Minute,
}

// Service is the htc-wsl service.
type Service struct {
	P Platform
	// Log is the service's log. New has each of its lines go to the log it
	// was given and on to the distribution's log, which htc-zygote sends to
	// fleetd as the log of windows.
	Log    *log.Logger
	Timing Timing
	// Distress, if set, tells fleetd when the link stays down.
	Distress func(ctx context.Context, s *wsl.Settings, problem string) error

	poke  chan struct{}
	local *log.Logger // the log New was given, alone: for lines only Windows keeps

	mu        sync.Mutex
	settings  *wsl.Settings
	conn      *linkConn
	state     linkState
	vmStale   bool
	lastErr   string
	advice    string // what to do about lastErr, if someone must
	step      string // what the service does while the distribution does not run
	downSince time.Time
	heard     time.Time // when a link last said something
	reported  time.Time // when a link last said whether jobs run
	reason    string    // why the owner counts as here, as last logged
	unseen    string    // why whether the owner is here cannot be told, as last logged
	known     bool      // whether reason is known yet
	gpu       wsl.GPU   // the owner's use of the GPU, as last reported
	nextID    int
	waiters   map[string]*waiter
	distress  time.Time     // when fleetd may hear of the link again
	sent      chan struct{} // closed when a round of reports has gone out
	backlog   []string      // log lines from while the link was down
	added     int           // how many lines have been added to the end of backlog
	noted     notes         // what Note said, and when

	lastGlance    *glance.Glance // what htc-zygote last said for a glance
	glanceTrouble string         // why htc-zygote last could not say, as logged
	shared        sharedGlance   // htc-zygote's last glance, for everybody
	glanceStale   time.Time      // a glance asked before this is out of date: a pause or resume came after
	linkCurrent   bool           // the distribution's link is known to be the package's
	linkRetry     time.Time      // when a failed check of the link may be made again

	leave   chan leaveRequest   // Uninstall, to Run
	leaving *leaveRequest       // what ended the link; Run's alone
	restart chan restartRequest // "htc-wsl restart", to Run
}

// leaveRequest is an Uninstall waiting for Run.
type leaveRequest struct {
	line func(string)
	done chan error
}

// restartRequest is an "htc-wsl restart" waiting for Run.
type restartRequest struct {
	ctx     context.Context // the client's; Run drops the request once it ends
	vm      bool            // WSL's virtual machine too
	force   bool            // even while jobs run, or while that is not known
	by      string          // who asked
	started chan struct{}   // closed when the restart begins
	done    chan restartResult
}

// restartResult is what came of a restartRequest.
type restartResult struct {
	err       error // why the distribution was not restarted
	vmStopped bool  // WSL's virtual machine is known to have stopped
	failed    error // why the service's last try to run the distribution failed, before the restart
}

// maxBacklog is how many log lines wait for the link.
const maxBacklog = 200

// maxQueue is how many log lines wait for a running link before they all
// wait for the next link instead: twice maxBacklog, which the link starts
// with.
const maxQueue = 2 * maxBacklog

// maxLine is the longest line of the log that goes to the distribution: the
// rest is cut.
const maxLine = 8 << 10

// waiter is a command that waits for the link's results.
type waiter struct {
	lines chan string
	exit  chan int
}

// linkState is what the link last said.
type linkState struct {
	known          bool
	jobs           int
	wslConfCurrent bool
	problem        string // why htc-zygote does not run with the settings in use
}

// linkConn is a running link, which several goroutines write to.
type linkConn struct {
	mu   sync.Mutex // for writing to conn
	conn Conn

	// The log lines that wait for sendLines; the Service's mu guards them.
	lines []queued
	ended bool          // the link ended: sendLines returns
	wake  chan struct{} // lines has more, or the link ended
	done  chan struct{} // closed when sendLines returns
}

func newLinkConn(conn Conn) *linkConn {
	return &linkConn{conn: conn, wake: make(chan struct{}, 1), done: make(chan struct{})}
}

// poke wakes sendLines.
func (c *linkConn) poke() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// queued is a log line that waits for sendLines.
type queued struct {
	line string // what the link is sent
	kept string // what waits for the next link if it is not sent: keep's form
}

func (c *linkConn) send(r *wsl.Report) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return r.Encode(c.conn)
}

// New makes the service. From then on, each line logged to logger, by any
// part of htc-wsl, also goes to the distribution's log: logger is the
// service's alone.
func New(p Platform, logger *log.Logger) *Service {
	s := &Service{P: p, Log: logger, Timing: DefaultTiming, poke: make(chan struct{}, 1),
		waiters: map[string]*waiter{}, sent: make(chan struct{}), leave: make(chan leaveRequest),
		restart: make(chan restartRequest)}
	s.local = log.New(logger.Writer(), logger.Prefix(), logger.Flags())
	// The line goes on without the time and the prefix, which local adds.
	logger.SetOutput(passOn{s})
	logger.SetPrefix("")
	logger.SetFlags(0)
	return s
}

// passOn is the output of the service's log: it writes each line to the
// log New was given, and passes it on to the distribution's log.
type passOn struct{ s *Service }

func (p passOn) Write(b []byte) (int, error) {
	line := strings.TrimSuffix(string(b), "\n")
	err := p.s.local.Output(2, line)
	p.s.pass(line)
	return len(b), err
}

// clip cuts a line of the log longer than maxLine, and says so.
func clip(line string) string {
	if len(line) <= maxLine {
		return line
	}
	n := maxLine
	for n > 0 && !utf8.RuneStart(line[n]) {
		n--
	}
	return fmt.Sprintf("%s ... (%d more bytes)", line[:n], len(line)-n)
}

// Poke has the service send the owner's and the host's reports now, for
// when a session, the power or a network changed.
func (s *Service) Poke() {
	select {
	case s.poke <- struct{}{}:
	default:
	}
}

// logf logs a line, which the log passes on to the distribution's log.
func (s *Service) logf(format string, args ...any) {
	s.Log.Printf(format, args...)
}

// Note logs a line, and passes it on to the distribution's log, as logf
// does, unless it said the same line within Timing.Repeat: what fails over
// and over, such as a session's helper, is said once, then again at most
// every Timing.Repeat with how many times it was left out. Platform's code
// may call it from any goroutine.
func (s *Service) Note(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	s.mu.Lock()
	line, ok := s.noted.pass(line, time.Now(), s.Timing.Repeat)
	s.mu.Unlock()
	if ok {
		s.logf("%s", line)
	}
}

// notes are the lines that Note said, and when.
type notes map[string]*noted

// noted is when Note last said a line, and how many times it left it out
// since.
type noted struct {
	at     time.Time
	missed int
}

// pass is the line to log, and whether to log it: a line said within every
// before is left out, and one said again after that says how many times it
// was. Lines not said for twice every are forgotten.
func (n *notes) pass(line string, now time.Time, every time.Duration) (string, bool) {
	if every <= 0 {
		return line, true
	}
	if *n == nil {
		*n = notes{}
	}
	for l, x := range *n {
		if now.Sub(x.at) > 2*every {
			delete(*n, l)
		}
	}
	x, ok := (*n)[line]
	if ok && now.Sub(x.at) < every {
		x.missed++
		return "", false
	}
	out := line
	if ok && x.missed > 0 {
		out = fmt.Sprintf("%s (%d more times since %s)", line, x.missed, x.at.UTC().Format("15:04:05 UTC"))
	}
	(*n)[line] = &noted{at: now}
	return out, true
}

// logNext logs a line, and passes it on to the distribution's log when the
// link next starts: the distribution's log goes with a restart, which may
// come before htc-zygote reads it.
func (s *Service) logNext(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	s.local.Print(line)
	s.mu.Lock()
	s.keep(clip(line))
	s.mu.Unlock()
}

// keep keeps a line for the next link, the last maxBacklog. s.mu is held.
func (s *Service) keep(line string) {
	s.backlog = append(s.backlog, stamp(line))
	s.added++
	s.trim()
}

// trim keeps the last maxBacklog lines of the backlog. s.mu is held.
func (s *Service) trim() {
	if len(s.backlog) > maxBacklog {
		s.backlog = s.backlog[len(s.backlog)-maxBacklog:]
	}
}

// stamp is a line with the time, as it waits for the next link.
func stamp(line string) string { return time.Now().UTC().Format(time.RFC3339) + " " + line }

// pass passes a line of the log on to the distribution's log: sendLines
// sends it while the link runs, or it waits for the next link. It never
// waits for the link itself. It takes s.mu, so nothing logs while holding
// s.mu.
func (s *Service) pass(line string) {
	line = clip(line)
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.conn
	switch {
	case c == nil:
		s.keep(line)
	case len(c.lines) >= maxQueue:
		// The link does not read: what waits for it waits for the next
		// one, in order, with the line.
		s.unqueue(c)
		s.keep(line)
	default:
		c.lines = append(c.lines, queued{line: line, kept: stamp(line)})
		c.poke()
	}
}

// sendLines sends the log lines that wait on c, in order, until the link
// ends. If the link fails, they wait for the next one.
func (s *Service) sendLines(c *linkConn) {
	defer close(c.done)
	for {
		s.mu.Lock()
		lines, ended := c.lines, c.ended
		c.lines = nil
		// The backlog's lines added from now on came after these.
		mark := s.added
		s.mu.Unlock()
		if ended {
			return
		}
		if len(lines) == 0 {
			<-c.wake
			continue
		}
		for i, q := range lines {
			if err := c.send(wsl.NewReport(wsl.KindLog).Set("Line", q.line)); err != nil {
				// These came after the backlog's lines from before they
				// were taken, and before those added since.
				kept := make([]string, 0, len(lines)-i)
				for _, q := range lines[i:] {
					kept = append(kept, q.kept)
				}
				s.mu.Lock()
				at := len(s.backlog) - min(s.added-mark, len(s.backlog))
				s.backlog = slices.Concat(s.backlog[:at], kept, s.backlog[at:])
				s.trim()
				s.mu.Unlock()
				return
			}
		}
	}
}

// unqueue has the lines that wait on c wait for the next link instead, after
// the backlog: while c is s.conn, every line of the backlog came before
// them. s.mu is held.
func (s *Service) unqueue(c *linkConn) {
	for _, q := range c.lines {
		s.backlog = append(s.backlog, q.kept)
	}
	s.added += len(c.lines)
	c.lines = nil
	s.trim()
}

// WaitReported waits for two rounds of reports to go out after it is
// called, at most d: after Poke, the owner's report then holds what
// changed before.
func (s *Service) WaitReported(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	for range 2 {
		s.mu.Lock()
		ch := s.sent
		s.mu.Unlock()
		select {
		case <-ch:
		case <-t.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// errRestarted ends a link whose distribution the service restarted.
var errRestarted = errors.New("the distribution is restarting")

// errLeaving ends the link for Uninstall.
var errLeaving = errors.New("the distribution is being removed")

// Run keeps the link running until ctx ends.
func (s *Service) Run(ctx context.Context) {
	wait := s.Timing.Backoff
	for ctx.Err() == nil {
		started := time.Now()
		err := s.runLink(ctx)
		if ctx.Err() != nil {
			return
		}
		if s.leaving != nil {
			s.removed(ctx, *s.leaving)
			return
		}
		s.mu.Lock()
		steady := s.heard.Sub(started) >= s.Timing.Steady
		s.mu.Unlock()
		if steady {
			wait = s.Timing.Backoff
		}
		s.P.KeepAwake(false)
		var failed error
		if !errors.Is(err, errRestarted) {
			if err == nil {
				err = errors.New("the link ended")
			}
			failed = err
			var adv advised
			s.mu.Lock()
			s.lastErr = err.Error()
			s.advice = ""
			if errors.As(err, &adv) {
				s.advice = adv.Advice()
			}
			if steady {
				s.downSince = s.heard
			} else if s.downSince.IsZero() {
				s.downSince = time.Now()
			}
			s.mu.Unlock()
			s.logf("link: %v", err)
			s.maybeDistress(ctx, err)
		}
		s.setStep("trying again at " + time.Now().Add(wait).Format("15:04:05"))
		t := time.NewTimer(wait)
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case req := <-s.leave:
				t.Stop()
				s.removed(ctx, req)
				return
			case req := <-s.restart:
				if s.forceRestart(ctx, req, nil, failed) {
					t.Stop()
					waiting = false
				}
			case <-t.C:
				waiting = false
			}
		}
		wait = min(wait*2, s.Timing.MaxBackoff)
	}
}

// removed removes the distribution, with the link stopped, and then answers
// each Uninstall until ctx ends. The link does not start again.
func (s *Service) removed(ctx context.Context, req leaveRequest) {
	s.P.KeepAwake(false)
	s.mu.Lock()
	s.lastErr = "removed, for the uninstall"
	s.mu.Unlock()
	for {
		err := s.P.Unregister(ctx, req.line)
		if err != nil {
			s.logf("removing the distribution: %v", err)
		} else {
			s.logf("the distribution is removed")
		}
		req.done <- err
		for again := false; !again; {
			select {
			case <-ctx.Done():
				return
			case req = <-s.leave:
				again = true
			case r := <-s.restart:
				r.done <- restartResult{err: errors.New("the distribution was removed, for the uninstall")}
			}
		}
	}
}

// uninstall has Run stop the link and remove the distribution, and waits.
func (s *Service) uninstall(ctx context.Context, line func(string)) int {
	req := leaveRequest{line: line, done: make(chan error, 1)}
	select {
	case s.leave <- req:
	case <-ctx.Done():
		return 1
	}
	select {
	case err := <-req.done:
		if err != nil {
			line(err.Error())
			return 1
		}
		return 0
	case <-ctx.Done():
		return 1
	}
}

// maybeDistress tells fleetd that the link stays down, at most once per
// DistressGap, and tries again after DistressAt if it could not.
func (s *Service) maybeDistress(ctx context.Context, err error) {
	s.mu.Lock()
	down, next, settings := s.downSince, s.distress, s.settings
	s.mu.Unlock()
	if s.Distress == nil || settings == nil || time.Since(down) < s.Timing.DistressAt || time.Now().Before(next) {
		return
	}
	problem := fmt.Sprintf("the distribution has not run since %s: %v", down.UTC().Format(time.RFC3339), err)
	wait := s.Timing.DistressGap
	if derr := s.Distress(ctx, settings, problem); derr != nil {
		wait = s.Timing.DistressAt
		s.Log.Printf("could not tell fleetd: %v", derr)
	} else {
		s.Log.Printf("told fleetd: %s", problem)
	}
	s.mu.Lock()
	s.distress = time.Now().Add(wait)
	s.mu.Unlock()
}

// load reads the settings and readies the distribution for them.
func (s *Service) load(ctx context.Context) (*wsl.Settings, *wsl.Report, error) {
	settings, err := s.P.Settings()
	if err != nil {
		return nil, nil, fmt.Errorf("settings: %w", err)
	}
	vmStale, err := s.P.Prepare(ctx, settings, s.setStep)
	if err != nil {
		return nil, nil, err
	}
	zygote, err := wsl.ZygoteFiles(s.P.Places(), settings.Files)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	s.settings = settings
	s.vmStale = s.vmStale || vmStale
	s.mu.Unlock()
	return settings, wsl.FilesReport(wsl.DistroConf(), zygote, settings.CA), nil
}

// silence waits until the link has said nothing for Timing.Silent, and
// returns false if ctx ends first. Time that the PC slept counts as one part
// of it at most.
func (s *Service) silence(ctx context.Context, heard <-chan struct{}) bool {
	const parts = 10
	t := time.NewTicker(s.Timing.Silent / parts)
	defer t.Stop()
	for n := 0; n < parts; {
		select {
		case <-ctx.Done():
			return false
		case <-heard:
			n = 0
		case <-t.C:
			n++
		}
	}
	return true
}

// advised is an error that says what someone must do about it.
type advised interface{ Advice() string }

// setStep says what the service does while the distribution does not run.
func (s *Service) setStep(step string) {
	s.mu.Lock()
	s.step = step
	s.mu.Unlock()
}

// linkUpgradeTime bounds the check, and the copy, of the distribution's
// link.
const linkUpgradeTime = 2 * time.Minute

// upgradeLink has the distribution's link be the package's, before the link
// starts: a newer package keeps the distribution, which has the link of the
// package that imported it. Once that is known it is not checked again
// until the service starts again, as it does for a new package. What fails
// is logged, and the link that is there runs; the check is not made again
// for Timing.LinkRetry. An Uninstall or a restart that comes meanwhile
// stops the check, and upgradeLink returns errLeaving or errRestarted.
func (s *Service) upgradeLink(ctx context.Context) error {
	for {
		s.mu.Lock()
		current, retry := s.linkCurrent, s.linkRetry
		s.mu.Unlock()
		if current || time.Now().Before(retry) {
			return nil
		}
		s.setStep("checking the distribution's htc-wsl-link")
		uctx, cancel := context.WithTimeout(ctx, linkUpgradeTime)
		type result struct {
			replaced bool
			err      error
		}
		done := make(chan result, 1)
		go func() {
			replaced, err := s.P.UpgradeLink(uctx)
			done <- result{replaced, err}
		}()
		var res result
		select {
		case res = <-done:
			cancel()
		case req := <-s.leave:
			cancel()
			<-done
			s.leaving = &req
			return errLeaving
		case req := <-s.restart:
			cancel()
			<-done
			if s.forceRestart(ctx, req, nil, nil) {
				return errRestarted
			}
			continue // refused: check again
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case res.err != nil:
			s.logf("keeping the distribution's htc-wsl-link, which may be older than htc-wsl: %v; it is checked again in %v",
				res.err, s.Timing.LinkRetry)
			s.mu.Lock()
			s.linkRetry = time.Now().Add(s.Timing.LinkRetry)
			s.mu.Unlock()
			return nil
		case res.replaced:
			s.logf("replaced the distribution's htc-wsl-link with the package's")
		}
		s.mu.Lock()
		s.linkCurrent = true
		s.mu.Unlock()
		return nil
	}
}

// runLink runs the link once, until it ends.
func (s *Service) runLink(ctx context.Context) (err error) {
	s.setStep("reading the settings and checking the distribution")
	settings, files, err := s.load(ctx)
	if err != nil {
		return err
	}
	if err := s.upgradeLink(ctx); err != nil {
		return err
	}
	s.setStep("starting the distribution")
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, err := s.P.Link(lctx)
	if err != nil {
		return fmt.Errorf("starting the link: %w", err)
	}
	c := newLinkConn(conn)
	s.mu.Lock()
	s.conn, s.state, s.step, s.lastErr, s.advice = c, linkState{}, "", "", ""
	// The backlog goes first.
	for _, line := range s.backlog {
		c.lines = append(c.lines, queued{line: "while the distribution was down: " + line, kept: line})
	}
	s.backlog = nil
	s.mu.Unlock()
	go s.sendLines(c)
	defer s.down(c)

	states := make(chan linkState, 1)
	readErr := make(chan error, 1)
	heard := make(chan struct{}, 1)
	go func() { readErr <- s.read(conn, states, heard) }()
	silent := make(chan struct{})
	go func() {
		if s.silence(lctx, heard) {
			close(silent)
			cancel()
			_ = conn.Close()
		}
	}()
	defer func() {
		select {
		case <-silent:
			err = errors.Join(fmt.Errorf("the distribution said nothing for %v", s.Timing.Silent), err)
		default:
		}
	}()

	sendAll := func(rs ...*wsl.Report) error {
		for _, r := range rs {
			if err := c.send(r); err != nil {
				return err
			}
		}
		return nil
	}
	if err := sendAll(s.P.Machine().Report(), files); err != nil {
		return s.end(conn, cancel, readErr, err)
	}
	lastFiles := files.Text()
	report := time.NewTicker(s.Timing.Report)
	defer report.Stop()
	reload := time.NewTicker(s.Timing.Reload)
	defer reload.Stop()
	for {
		if err := sendAll(s.reports(settings)...); err != nil {
			return s.end(conn, cancel, readErr, err)
		}
		s.mu.Lock()
		close(s.sent)
		s.sent = make(chan struct{})
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return s.end(conn, cancel, readErr, nil)
		case err := <-readErr:
			readErr <- err
			return s.end(conn, cancel, readErr, nil)
		case req := <-s.leave:
			s.leaving = &req
			return errors.Join(errLeaving, s.end(conn, cancel, readErr, nil))
		case <-report.C:
		case <-s.poke:
		case req := <-s.restart:
			if s.forceRestart(ctx, req, c, nil) {
				return errors.Join(errRestarted, s.end(conn, cancel, readErr, nil))
			}
		case st := <-states:
			if s.onState(lctx, c, settings, st) {
				// What the link still says is about the distribution that was
				// stopped.
				return errors.Join(errRestarted, s.end(conn, cancel, readErr, nil))
			}
		case <-reload.C:
			s.setStep("reading the settings again")
			ns, nf, err := s.load(ctx)
			s.setStep("")
			if err != nil {
				s.logf("keeping the settings in use: %v", err)
				continue
			}
			settings = ns
			if nf.Text() != lastFiles {
				lastFiles = nf.Text()
				if err := c.send(nf); err != nil {
					return s.end(conn, cancel, readErr, err)
				}
			}
		}
	}
}

// reports are the owner's and the host's reports.
func (s *Service) reports(settings *wsl.Settings) []*wsl.Report {
	owner := s.P.Owner(settings)
	s.mu.Lock()
	changed := !s.known || owner.Reason != s.reason || owner.Unseen != s.unseen
	s.reason, s.unseen, s.known, s.gpu = owner.Reason, owner.Unseen, true, owner.GPU
	s.mu.Unlock()
	if changed {
		switch {
		case owner.Reason != "":
			s.logf("the owner is here: %s", owner.Reason)
		case owner.Unseen != "":
			s.logf("whether the owner is here cannot be seen, so no job runs: %s", owner.Unseen)
		default:
			s.logf("the owner is away; jobs may run")
		}
	}
	out := []*wsl.Report{owner.Report()}
	host, err := s.P.Host()
	if err != nil {
		// Without a host report the guard blocks Windows' gateway; the
		// link ages the last one out.
		s.logf("Windows' networks: %v", err)
		return out
	}
	return append(out, host.Report())
}

// onState acts on the link's state: Windows stays awake while jobs run, and
// the distribution starts again, once none runs, when its settings changed. It
// says whether it stopped the distribution.
func (s *Service) onState(ctx context.Context, c *linkConn, settings *wsl.Settings, st linkState) bool {
	s.mu.Lock()
	vmStale := s.vmStale
	s.mu.Unlock()
	s.P.KeepAwake(settings.KeepAwake && st.jobs > 0)
	if st.jobs > 0 || (!vmStale && st.wslConfCurrent) {
		return false
	}
	what := "the distribution"
	if vmStale {
		what = "WSL's virtual machine"
	}
	s.logf("restarting %s for its new settings", what)
	s.setStep("restarting " + what + " for its new settings")
	s.detach(c)
	if _, err := s.P.Restart(ctx, vmStale); err != nil {
		s.reattach(c)
		s.setStep("")
		s.logf("restarting %s: %v", what, err)
		return false
	}
	if vmStale {
		// WSL stops the idle machine, which the service cannot see.
		if err := s.P.VMCurrent(); err != nil {
			s.logf("%v", err)
		}
	}
	s.mu.Lock()
	s.vmStale = s.vmStale && !vmStale
	s.mu.Unlock()
	return true
}

// forceRestart restarts the distribution, and WSL's virtual machine if
// asked, for "htc-wsl restart", and says whether it did. c is the running
// link, if any; failed is why the last link failed, if it did.
func (s *Service) forceRestart(ctx context.Context, req restartRequest, c *linkConn, failed error) bool {
	if err := req.ctx.Err(); err != nil {
		req.done <- restartResult{err: err}
		return false
	}
	// What runs may have changed while the request waited.
	if refusal := s.jobsRefusal(); refusal != "" && !req.force {
		req.done <- restartResult{err: errors.New(refusal)}
		return false
	}
	close(req.started)
	what := "the distribution"
	if req.vm {
		what = "the distribution and WSL's virtual machine"
	}
	s.setStep("restarting " + what + ", as " + req.by + " asked")
	s.detach(c)
	// The line waits for the next boot of the distribution, whose log the
	// restart empties, after the lines that wait for it already.
	s.logNext("restarting %s: asked by %s", what, req.by)
	vmStopped, err := s.P.Restart(ctx, req.vm)
	if err != nil {
		s.reattach(c)
		s.logf("restarting %s: %v", what, err)
		req.done <- restartResult{err: fmt.Errorf("restarting %s: %w", what, err)}
		return false
	}
	if vmStopped {
		if verr := s.P.VMCurrent(); verr != nil {
			s.logf("%v", verr)
		}
		s.mu.Lock()
		s.vmStale = false
		s.mu.Unlock()
	}
	req.done <- restartResult{vmStopped: vmStopped, failed: failed}
	return true
}

// jobsRefusal is why "htc-wsl restart" without -force may not restart the
// distribution now, or empty.
func (s *Service) jobsRefusal() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.conn != nil && s.state.known && s.state.jobs == 0:
		return ""
	case s.conn != nil && s.state.known:
		return fmt.Sprintf("Jobs are running (%d), and a restart stops them. To restart anyway: htc-wsl restart -force", s.state.jobs)
	}
	since := "the service started"
	if !s.reported.IsZero() {
		since = s.reported.Format("2006-01-02 15:04:05")
	}
	return "Whether jobs are running is not known: the distribution has not said since " + since +
		". A restart stops any that run. To restart anyway: htc-wsl restart -force"
}

// detach stops using the link c, if any, whose distribution is stopping:
// status says that it does not run, and log lines, with those not yet sent,
// wait for the next link.
func (s *Service) detach(c *linkConn) {
	if c == nil {
		return
	}
	s.mu.Lock()
	if s.conn == c {
		s.conn = nil
		s.unqueue(c)
	}
	s.mu.Unlock()
}

// reattach uses the link c again, if any, when its distribution did not
// stop, and sends it the lines that waited.
func (s *Service) reattach(c *linkConn) {
	if c == nil {
		return
	}
	s.mu.Lock()
	s.conn = c
	for _, line := range s.backlog {
		c.lines = append(c.lines, queued{line: line, kept: line})
	}
	s.backlog = nil
	c.poke()
	s.mu.Unlock()
}

// end closes the link and waits for it.
func (s *Service) end(conn Conn, cancel context.CancelFunc, readErr chan error, err error) error {
	_ = conn.Close()
	cancel()
	werr := conn.Wait()
	rerr := <-readErr
	return errors.Join(err, werr, ignoreEOF(rerr))
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// down forgets the link, ends its sendLines, whose lines wait for the next
// link, and answers whoever waits on a command.
func (s *Service) down(c *linkConn) {
	s.mu.Lock()
	if s.conn == c {
		s.conn = nil
	}
	s.unqueue(c)
	c.ended = true
	c.poke()
	waiters := s.waiters
	s.waiters = map[string]*waiter{}
	s.mu.Unlock()
	for _, w := range waiters {
		w.exit <- -1
	}
}

// read reads the link's reports until it ends.
func (s *Service) read(conn Conn, states chan linkState, heard chan<- struct{}) error {
	dec := wsl.NewDecoder(conn)
	for {
		r, err := dec.Decode()
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.heard = time.Now()
		s.mu.Unlock()
		select {
		case heard <- struct{}{}:
		default:
		}
		switch r.Kind {
		case wsl.KindState:
			st := linkState{known: true}
			v, _ := r.Get("JobsRunning")
			if st.jobs, err = strconv.Atoi(v); err != nil {
				return fmt.Errorf("the link's state: JobsRunning = %q", v)
			}
			v, ok := r.Get("WslConfCurrent")
			st.wslConfCurrent = !ok || v == "true"
			st.problem, _ = r.Get("Problem")
			s.mu.Lock()
			s.state, s.reported = st, time.Now()
			s.mu.Unlock()
			select {
			case <-states:
			default:
			}
			states <- st
		case wsl.KindLog:
			line, _ := r.Get("Line")
			// Only here: the line came from the distribution's log.
			s.local.Printf("distribution: %s", line)
		case wsl.KindResult:
			id, _ := r.Get("Id")
			s.mu.Lock()
			w := s.waiters[id]
			exit, done := r.Get("Exit")
			if done {
				delete(s.waiters, id)
			}
			s.mu.Unlock()
			if w == nil {
				continue
			}
			if l, ok := r.Get("Line"); ok {
				select {
				case w.lines <- l:
				default: // a client that does not read loses lines, not the link
				}
			}
			if done {
				code, err := strconv.Atoi(exit)
				if err != nil {
					code = -1
				}
				w.exit <- code
			}
		default:
			return fmt.Errorf("the link sent a report of kind %q", r.Kind)
		}
	}
}

// command has the link run a command, and passes on each line it prints.
func (s *Service) command(ctx context.Context, name string, line func(string)) (int, error) {
	return s.commandAs(ctx, name, "", line)
}

// commandAs is command for the person at the screen whose Windows account
// has the SID screen, if it is not empty: one of link.ScreenCommands.
func (s *Service) commandAs(ctx context.Context, name, screen string, line func(string)) (int, error) {
	w := &waiter{lines: make(chan string, 256), exit: make(chan int, 1)}
	s.mu.Lock()
	c := s.conn
	if c == nil {
		s.mu.Unlock()
		return 0, errors.New("the distribution is not running")
	}
	if screen != "" && !s.linkCurrent {
		// An older link would run the command as root.
		s.mu.Unlock()
		return 0, errors.New("the distribution's htc-wsl-link may be older than htc-wsl, and cannot be given the person at the screen")
	}
	s.nextID++
	id := strconv.Itoa(s.nextID)
	s.waiters[id] = w
	s.mu.Unlock()
	forget := func() {
		s.mu.Lock()
		delete(s.waiters, id)
		s.mu.Unlock()
	}
	r := wsl.NewReport(wsl.KindCommand).Set("Id", id).Set("Command", name)
	if screen != "" {
		r.Set("Screen", screen)
	}
	if err := c.send(r); err != nil {
		forget()
		return 0, err
	}
	for {
		select {
		case l := <-w.lines:
			line(l)
		case code := <-w.exit:
			for {
				select {
				case l := <-w.lines:
					line(l)
				default:
					if code < 0 {
						return code, errors.New("the distribution stopped")
					}
					return code, nil
				}
			}
		case <-ctx.Done():
			forget()
			_ = c.send(wsl.NewReport(wsl.KindCommand).Set("Id", id).Set("Cancel", "true"))
			return 0, ctx.Err()
		}
	}
}
