package agent

import (
	"context"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
)

const (
	// ExitStuck is the exit status of an agent that restarts itself because
	// its engine is stuck.
	ExitStuck = 70
	// restartFlush is how long an agent that restarts itself waits for its
	// log and audit trail to be on disk and sent.
	restartFlush = 10 * time.Second
)

// Exit asks the program to end now, without waiting for the engine. The
// program hands over the Docker sockets of components, and exits with Code.
type Exit struct {
	Code int
	Why  string
}

// Exits returns where the agent asks the program to end at once.
func (a *Agent) Exits() <-chan Exit { return a.exits }

// restartStuck has the program end, so that systemd or launchd starts it
// again: the engine is stuck. It records why, excuses the next start from
// counting toward the trial of a release, and waits a moment for the log and
// the audit trail to reach the service. The end counts as one that was not
// clean, as it is one; containers keep running.
func (a *Agent) restartStuck(why string) {
	ctx, cancel := context.WithTimeout(context.Background(), restartFlush)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.trail.record(auditAgentRestarted, audit.AppEvent{Subject: "agent", Reason: why})
		if err := a.store.update(excuseStart); err != nil {
			a.log.Error("could not save that the next start is a restart", "error", err)
		}
		a.flush(ctx)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	a.exit(Exit{Code: ExitStuck, Why: why})
}

// excuseStart has the next start not count toward the trial of a release: a
// restart of the agent by itself says nothing about the release.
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
