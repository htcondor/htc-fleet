package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
)

const (
	notAnswering = "Ready = false\nJobsBlockedBy = fault\nJobsReason = \"the startd does not answer\"\n"
	startdFails  = "the STARTD exited 3 times in a row soon after it started (last: exited with status 4): ERROR 'Out of memory.'"
)

// reportSays sets what the report command prints.
func (w *world) reportSays(out string) {
	w.docker.mu.Lock()
	w.docker.reportOut = out
	w.docker.mu.Unlock()
}

// trying is version 2 of the release that reports, after version 1 runs, and
// what the reports say from then on.
func trying(w *world, says string) string {
	w.t.Helper()
	w.reportSays("Ready = true\n")
	g := w.want(reporting())
	w.start(0)
	w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
	r := sample("2")
	r.Epoch = 2
	r.Components[1].Report = []string{"report"}
	w.reportSays(says)
	return w.want(r)
}

func (w *world) good() *api.Desired { return w.agent.store.get().Good }

// A release on trial works only once the report of each component that says
// whether it is ready says so, for a minute.
func TestTrialWaitsUntilReady(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := trying(w, notAnswering)
		w.until("version 2", 10*time.Minute, func() bool { return w.runs("ep", "2") })
		time.Sleep(10 * time.Minute)
		if s := w.agent.store.get(); s.Trial == nil || w.settled(g) {
			t.Fatalf("not ready, and the trial is over: %+v", s)
		}
		w.reportSays("Ready = true\n")
		start := time.Now()
		w.until("version 2 in effect", 5*time.Minute, func() bool { return w.settled(g) && w.agent.store.get().Trial == nil })
		if took := time.Since(start); took < healthyAfter {
			t.Errorf("good %s after it was ready", took)
		}
		if w.fleet.Status().RolledBack {
			t.Error("rolled back")
		}
	})
}

// A component that is ready again and again, but not for a minute, does not
// make the release good.
func TestTrialReadyMustLast(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := trying(w, notAnswering)
		w.until("version 2", 10*time.Minute, func() bool { return w.runs("ep", "2") })
		for range 10 {
			w.reportSays("Ready = true\n")
			time.Sleep(reportEvery)
			w.reportSays(notAnswering)
			time.Sleep(reportEvery)
		}
		if w.settled(g) || w.agent.store.get().Trial == nil {
			t.Error("good, though never ready for a minute")
		}
	})
}

// A component whose report says that something fails condemns the release on
// trial, and the reason is the service's to see.
func TestTrialFailsWhenADaemonKeepsExiting(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		trying(w, notAnswering)
		w.until("version 2", 10*time.Minute, func() bool { return w.runs("ep", "2") })
		w.reportSays("Ready = false\nFailing = \"" + startdFails + "\"\n")
		w.until("the rollback", 10*time.Minute, func() bool {
			st := w.fleet.Status()
			return w.runs("ep", "1") && st.RolledBack && st.Refused == "release sample 2 did not work: ep: "+startdFails
		})
		if !strings.Contains(w.log(), startdFails) {
			t.Error("not logged")
		}
	})
}

// One that never becomes ready condemns the release after readyLimit.
func TestTrialFailsWhenNeverReady(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		trying(w, notAnswering)
		w.until("version 2", 10*time.Minute, func() bool { return w.runs("ep", "2") })
		start := time.Now()
		w.until("the rollback", readyLimit+10*time.Minute, func() bool {
			st := w.fleet.Status()
			return w.runs("ep", "1") && st.RolledBack &&
				st.Refused == "release sample 2 did not work: ep was not ready after 30m0s: the startd does not answer"
		})
		if took := time.Since(start); took < readyLimit {
			t.Errorf("rolled back after %s", took)
		}
	})
}

// Reports that do not say whether the component is ready leave the trial as
// it was.
func TestTrialWithoutReady(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		g := trying(w, "JobsBlockedBy = fault\nJobsReason = \"the startd does not answer\"\n")
		w.until("version 2 in effect", 5*time.Minute, func() bool { return w.runs("ep", "2") && w.settled(g) })
	})
}

// What fails in a release that works shows as the component's failure, and
// goes away once the report no longer says so.
func TestFailingShows(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.reportSays("Failing = \"" + startdFails + "\"\n")
		w.until("the failure", 5*time.Minute, func() bool {
			c := w.component("ep")
			return c.State == "failed" && c.Error == startdFails
		})
		if a := w.activity(StateProblem); a.Why != "ep failed: "+startdFails {
			t.Errorf("activity %q", a.Why)
		}
		if w.good() == nil || w.fleet.Status().RolledBack {
			t.Error("not as it was")
		}
		w.reportSays("")
		w.until("the recovery", 5*time.Minute, func() bool { return w.component("ep").State == "running" })
		w.recorded("component.failed ep")
	})
}

// A report too old to say what happens now says nothing of a failure.
func TestFailingWhenTheReportIsOld(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.reportSays("Failing = \"" + startdFails + "\"\n")
		w.until("the failure", 5*time.Minute, func() bool { return w.component("ep").State == "failed" })
		w.reportSays("no news")
		w.until("no failure", 5*time.Minute, func() bool { return w.component("ep").State == "running" })
	})
}
