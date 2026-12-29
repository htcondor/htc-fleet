package agent

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
)

// done is what the service was told of staff's requests.
func (w *world) done() api.RequestsDone {
	if st := w.fleet.Status(); st != nil && st.Requests != nil {
		return *st.Requests
	}
	return api.RequestsDone{}
}

// Staff's requests are each carried out once, and the service is told. A
// restart of htc-zygote ends the agent cleanly and leaves the containers and
// their jobs running; the next run does not restart again.
func TestStaffRequests(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		r := w.signed(sample("1"))
		w.fleet.Want(api.Desired{Release: r, DumpGoroutines: "d1"})
		w.until("the goroutines", time.Minute, func() bool {
			return w.done().DumpGoroutines == "d1" && strings.Contains(strings.Join(w.sentLogs(agentSource), "\n"), `msg=goroutines why="staff asked, request d1"`)
		})
		w.recorded("agent.goroutines agent staff asked")
		w.fleet.Want(api.Desired{Release: r, DumpGoroutines: "d1", Values: map[string]string{"cores": "1"}})
		time.Sleep(time.Minute)
		if n := strings.Count(w.log(), "why=\"staff asked, request d1\""); n != 1 {
			t.Errorf("%d dumps for one request", n)
		}

		w.docker.mu.Lock()
		before := len(w.docker.log)
		w.docker.mu.Unlock()
		w.fleet.Want(api.Desired{Release: r, DumpGoroutines: "d1", RestartHTCZygote: "r1"})
		select {
		case <-w.gone:
		case <-time.After(time.Minute):
			t.Fatal("the agent did not end")
		}
		if !w.agent.Restarting() {
			t.Error("not restarting")
		}
		w.recorded("agent.restarted agent staff asked", "agent.stopped agent staff asked to restart htc-zygote, request r1; containers keep running")
		// As the program and then systemd do.
		w.agent.HandOffDocker(time.Second)
		w.stop()
		w.start(0)
		w.until("the restart reported", time.Minute, func() bool { return w.done().RestartHTCZygote == "r1" })
		time.Sleep(5 * time.Minute)
		select {
		case <-w.gone:
			t.Fatal("restarted again")
		default:
		}
		w.docker.mu.Lock()
		if changed := w.docker.log[before:]; len(changed) > 0 || w.docker.jobs() != 1 {
			t.Errorf("the restart changed %v", changed)
		}
		w.docker.mu.Unlock()
		w.notRecorded("jobs.held", "jobs.stopped")
		if n := strings.Count(w.log(), "why=\"staff asked, request d1\""); n != 1 {
			t.Errorf("%d dumps for one request after the restart", n)
		}
	})
}

// A restart that staff ask for while the engine is stuck ends the program
// without the engine. The next start does not count toward the trial of a
// release in progress.
func TestStaffRestartOfAStuckEngine(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		hang := make(chan struct{})
		w.docker.mu.Lock()
		w.docker.networksHang = hang
		w.docker.mu.Unlock()
		time.Sleep(time.Minute)
		// Stuck, so the engine cannot end the trial.
		if err := w.agent.store.update(func(s *State) { s.Trial = &Trial{Key: planKey(s.Desired)} }); err != nil {
			t.Fatal(err)
		}
		w.fleet.Want(api.Desired{Release: w.signed(sample("1")), RestartHTCZygote: "r1"})
		asked := time.Now()
		var x Exit
		select {
		case x = <-w.agent.Exits():
		case <-time.After(restartGrace + time.Minute):
			t.Fatal("no exit")
		}
		if took := time.Since(asked); x.Code != 0 || !strings.Contains(x.Why, "request r1") || took < restartGrace {
			t.Errorf("exit %+v after %s", x, took)
		}
		// The program notes it once it has handed over the Docker sockets.
		if r, _ := readRuns(w.cfg); r.Running == nil {
			t.Error("the end is noted as clean before the program exits")
		}
		w.recorded("agent.restarted agent staff asked")
		if tr := w.agent.store.get().Trial; tr == nil || tr.Excused != 1 {
			t.Errorf("trial %+v", tr)
		}
		w.agent.EndsCleanly()
		if r, _ := readRuns(w.cfg); r.Running != nil {
			t.Error("the end is not noted as clean")
		}
		w.docker.mu.Lock()
		w.docker.networksHang = nil
		w.docker.mu.Unlock()
		close(hang)
		w.kill()
		w.start(0)
		synctest.Wait()
		if tr := w.agent.store.get().Trial; tr == nil || tr.Excused != 0 || tr.Starts != 0 {
			t.Errorf("trial after the restart %+v", tr)
		}
	})
}
