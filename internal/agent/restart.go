package agent

import (
	"context"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/htcondor/htc-fleet/api"
)

const (
	// ExitStuck is the exit status of an agent that restarts itself because
	// its engine is stuck.
	ExitStuck = 70
	// restartFlush is how long an agent that restarts itself waits for its
	// log and audit trail to be on disk and sent.
	restartFlush = 10 * time.Second
	// restartGrace is how long a restart that staff asked for waits for the
	// engine to return, which it does at its next look, before the program
	// ends without it. A look takes well under a minute.
	restartGrace = 2 * time.Minute
)

// Exit asks the program to end now, without waiting for the engine. The
// program hands over the Docker sockets of components, notes with
// EndsCleanly that the end is clean, and exits with Code, within a limit of
// its own: what the engine holds may keep the hand-over from finishing.
type Exit struct {
	Code int
	Why  string
}

// Exits returns where the agent asks the program to end at once.
func (a *Agent) Exits() <-chan Exit { return a.exits }

// restartStuck has the program end, so that systemd or launchd starts it
// again: the engine is stuck. It records why, excuses the next start from
// counting toward the trial of a release, and waits a moment for the log and
// the audit trail to reach the service. Containers keep running. The program
// notes the end as clean once it has handed over the Docker sockets, so that
// it does not count as a crash.
func (a *Agent) restartStuck(why string) {
	ctx, cancel := context.WithTimeout(context.Background(), restartFlush)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.trail.record(auditAgentRestarted, audit.AppEvent{Subject: "agent", Reason: why})
		if a.excuse() {
			if err := a.store.update(excuseStart); err != nil {
				a.log.Error("could not save that the next start is a restart", "error", err)
			}
		}
		a.flush(ctx)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	a.exit(Exit{Code: ExitStuck, Why: why})
}

// excuse reports whether this run is yet to excuse the next start, and from
// now on, that it has: a run ends once.
func (a *Agent) excuse() bool { return !a.excused.Swap(true) }

// EndsCleanly notes that this run of the agent ends cleanly, as the program
// is about to exit after the agent asked it to through Exits.
func (a *Agent) EndsCleanly() { a.ended() }

// excuseStart has the next start not count toward the trial of a release: a
// restart of the agent, by itself or as staff asked, says nothing about the
// release.
func excuseStart(s *State) {
	if s.Trial != nil {
		t := *s.Trial
		t.Excused++
		s.Trial = &t
	}
}

// exit asks the program to end, once.
func (a *Agent) exit(x Exit) {
	select {
	case a.exits <- x:
	default:
	}
}

// flush waits until what the agent logged is in the spool, the audit trail is
// on disk, and the sender has nothing left, or until ctx ends.
func (a *Agent) flush(ctx context.Context) {
	a.logs.sync(ctx)
	if err := a.trail.journal.Flush(ctx); err != nil {
		a.log.Error("could not save the audit trail", "error", err)
	}
	a.sender.wake()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if records, lines, _ := a.sender.state(); records == 0 && lines == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Restarting reports whether staff asked for a restart of htc-zygote. Once
// Run returns, the program hands over the Docker sockets of components and
// exits cleanly, for systemd or launchd to start it again; containers keep
// running.
func (a *Agent) Restarting() bool {
	select {
	case <-a.restarting:
		return true
	default:
		return false
	}
}

// leaving returns what the engine is to return at once on, leaving the
// containers running: leave closed, or a restart that staff asked for. If
// the engine does not return within restartGrace of the latter, the program
// ends without it. The goroutine ends once the engine has returned, as
// shown by ended closing.
func (a *Agent) leaving(leave <-chan struct{}) <-chan struct{} {
	quit := make(chan struct{})
	go func() {
		select {
		case <-leave:
		case <-a.restarting:
			go a.restartWithout(time.NewTimer(restartGrace))
		case <-a.engine.ended:
			return
		}
		close(quit)
	}()
	return quit
}

// restartWithout ends the program when the timer fires, unless the engine
// has returned by then, and the program ends after Run returns.
func (a *Agent) restartWithout(limit *time.Timer) {
	defer limit.Stop()
	select {
	case <-a.engine.ended:
		return
	case <-limit.C:
	}
	a.log.Error("the engine did not return for the restart that staff asked for; htc-zygote ends without it", "waited", restartGrace)
	ctx, cancel := context.WithTimeout(context.Background(), restartFlush)
	defer cancel()
	a.flush(ctx)
	select {
	case <-a.engine.ended:
		return // while the log was sent
	default:
	}
	a.exit(Exit{Why: a.restartWhy})
}

// carryOut does what staff asked of htc-zygote in d that it has not done
// yet, each once. It runs beside the engine, which may be stuck.
func (a *Agent) carryOut(d *api.Desired) {
	if d == nil {
		return
	}
	done := a.store.get().Requests
	if id := d.DumpGoroutines; id != "" && id != done.DumpGoroutines {
		a.log.Info("staff asked for the goroutines", "request", id)
		a.trail.record(auditAgentGoroutines, audit.AppEvent{Subject: "agent", Reason: "staff asked", Details: map[string]any{"Request": id}})
		a.DumpGoroutines("staff asked, request " + id)
		a.doneWith(func(r *api.RequestsDone) { r.DumpGoroutines = id })
	}
	if id := d.RestartHTCZygote; id != "" && id != done.RestartHTCZygote {
		// Noted first, so that the next run does not restart again; if that
		// cannot be noted, it does not restart at all. The next start does
		// not count toward the trial of a release: staff may well restart a
		// new release that is stuck.
		excuse := a.excuse()
		if err := a.store.update(func(s *State) {
			s.Requests.RestartHTCZygote = id
			if excuse {
				excuseStart(s)
			}
		}); err != nil {
			a.excused.Store(!excuse)
			a.log.Error("could not save that a request of staff is done", "error", err)
			return
		}
		notify(a.changed)
		why := "staff asked to restart htc-zygote, request " + id
		a.log.Info("restarting htc-zygote, as staff asked; containers keep running", "request", id)
		a.trail.record(auditAgentRestarted, audit.AppEvent{Subject: "agent", Reason: "staff asked", Details: map[string]any{"Request": id}})
		a.restartOnce.Do(func() {
			a.restartWhy = why
			close(a.restarting)
		})
	}
}

// doneWith notes a request as done, and says whether it could.
func (a *Agent) doneWith(f func(*api.RequestsDone)) bool {
	if err := a.store.update(func(s *State) { f(&s.Requests) }); err != nil {
		a.log.Error("could not save that a request of staff is done", "error", err)
		return false
	}
	notify(a.changed)
	return true
}
