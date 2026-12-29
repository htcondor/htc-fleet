package agent

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// dogLog keeps what a watchdog logs.
type dogLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *dogLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *dogLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// count counts the lines with every one of these.
func (l *dogLog) count(all ...string) int {
	n := 0
	for line := range strings.Lines(l.String()) {
		if !strings.Contains(line, "part=") && containsAll(line, all) {
			n++
		}
	}
	return n
}

func containsAll(s string, all []string) bool {
	for _, one := range all {
		if !strings.Contains(s, one) {
			return false
		}
	}
	return true
}

// dumps counts the dumps in a log, by their first lines.
func dumps(log string) int { return strings.Count(log, "msg=goroutines why=") }

// watching runs a watchdog whose loop finishes a round every 10 seconds
// unless stop is closed.
func watching(t *testing.T, f func(d *watchdog, log *dogLog, stop func())) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		log := &dogLog{}
		d := newWatchdog(slog.New(slog.NewTextHandler(log, nil)))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go d.run(ctx)
		stopped := make(chan struct{})
		go func() {
			tick := time.NewTicker(10 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-stopped:
					return
				case <-tick.C:
					d.done()
				}
			}
		}()
		var once sync.Once
		f(d, log, func() { once.Do(func() { close(stopped) }) })
	})
}

// A job that runs well past its limit is named once, with the goroutines,
// and the goroutines are not written again within dumpPause.
func TestOverrunningJob(t *testing.T) {
	watching(t, func(d *watchdog, log *dogLog, _ func()) {
		j := d.begin("ep", "stop", 2*time.Minute)
		time.Sleep(2*time.Minute + overrunBy - watchEvery)
		synctest.Wait()
		if log.count(`msg="a job of the engine has run past its limit"`) != 0 {
			t.Fatal("warned before the limit and the margin were over")
		}
		time.Sleep(2 * watchEvery)
		synctest.Wait()
		if n := log.count("level=WARN", `msg="a job of the engine has run past its limit"`, "about=ep", "what=stop", "limit=2m0s"); n != 1 {
			t.Fatalf("%d warnings\n%s", n, log)
		}
		if dumps(log.String()) != 1 || !strings.Contains(log.String(), "TestOverrunningJob") {
			t.Fatalf("no dump with this test's goroutine\n%s", log)
		}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if log.count(`msg="a job of the engine has run past its limit"`) != 1 || dumps(log.String()) != 1 {
			t.Fatalf("warned again\n%s", log)
		}

		// Another job: a warning, and no dump so soon.
		k := d.begin("vpn", "remove", time.Minute)
		time.Sleep(time.Minute + overrunBy + watchEvery)
		synctest.Wait()
		if log.count(`msg="a job of the engine has run past its limit"`, "about=vpn") != 1 || dumps(log.String()) != 1 ||
			log.count("not written again so soon") != 1 {
			t.Fatalf("not one warning and no dump\n%s", log)
		}

		// Once dumpPause is over, a dump again.
		time.Sleep(dumpPause)
		l := d.begin("prune", "prune", time.Minute)
		time.Sleep(time.Minute + overrunBy + watchEvery)
		synctest.Wait()
		if dumps(log.String()) != 2 {
			t.Fatalf("%d dumps\n%s", dumps(log.String()), log)
		}
		d.end(j)
		d.end(k)
		d.end(l)
		if d.trouble() != "" {
			t.Errorf("the loop counts as stuck: %s", d.trouble())
		}
	})
}

// A job that ends in time is not named.
func TestJobInTime(t *testing.T) {
	watching(t, func(d *watchdog, log *dogLog, _ func()) {
		j := d.begin("ep", "stop", time.Minute)
		time.Sleep(time.Minute + overrunBy - watchEvery)
		d.end(j)
		time.Sleep(time.Hour)
		synctest.Wait()
		if log.String() != "" {
			t.Fatal(log)
		}
	})
}

// A loop that finishes no round for stallAfter is a problem until it
// finishes one again. Once it has been stuck for restartAfter, the agent is
// asked to restart, once, without another dump.
func TestStuckLoop(t *testing.T) {
	watching(t, func(d *watchdog, log *dogLog, stop func()) {
		told := 0
		var restarts []string
		var mu sync.Mutex
		d.told = func() {
			mu.Lock()
			defer mu.Unlock()
			told++
		}
		d.restart = func(why string) {
			mu.Lock()
			defer mu.Unlock()
			restarts = append(restarts, why)
		}
		restarted := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(restarts)
		}
		time.Sleep(time.Minute)
		stop()
		synctest.Wait()
		d.enter(phasePublish)
		time.Sleep(stallAfter - watchEvery)
		synctest.Wait()
		if d.trouble() != "" {
			t.Fatal("stuck too soon")
		}
		time.Sleep(2 * watchEvery)
		synctest.Wait()
		if p := d.trouble(); !strings.Contains(p, "while "+phasePublish) || !strings.Contains(p, "goroutines") {
			t.Fatalf("problem %q", p)
		}
		if log.count("level=WARN", `msg="the engine's loop is stuck"`) != 1 || dumps(log.String()) != 1 {
			t.Fatalf("no warning and dump\n%s", log)
		}
		d.mu.Lock()
		since := d.round
		d.mu.Unlock()
		time.Sleep(time.Until(since.Add(restartAfter)) - watchEvery)
		synctest.Wait()
		if r := restarted(); len(r) != 0 {
			t.Fatalf("restarted too soon: %q", r)
		}
		time.Sleep(2 * watchEvery)
		synctest.Wait()
		if r := restarted(); len(r) != 1 || !strings.Contains(r[0], "stuck while "+phasePublish) {
			t.Fatalf("restarts %q", r)
		}
		if log.count("level=ERROR", `msg="restarting htc-zygote, as its engine's loop is stuck"`) != 1 || dumps(log.String()) != 1 {
			t.Fatalf("not one restart logged, or dumped again\n%s", log)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if log.count(`msg="the engine's loop is stuck"`) != 1 || dumps(log.String()) != 1 || len(restarted()) != 1 {
			t.Fatalf("warned or restarted again\n%s", log)
		}
		d.done()
		if d.trouble() != "" || log.count("level=INFO", "moves again") != 1 {
			t.Fatalf("problem %q\n%s", d.trouble(), log)
		}
		mu.Lock()
		defer mu.Unlock()
		if told != 2 {
			t.Errorf("told %d times", told)
		}
	})
}

// A dump fits in lines that the collector takes whole.
func TestDumpParts(t *testing.T) {
	text := strings.Repeat("goroutine 1 [running]:\n\tmain.f(0x1)\n\t\t/x.go:1 +0x2\n\n", 2000) +
		strings.Repeat("é\t", 10000) + "\nend\n"
	parts := splitLines(text, dumpPart)
	if strings.Join(parts, "") != text {
		t.Fatal("parts lost text")
	}
	for i, p := range parts {
		if q := quoted(p); q > dumpPart || q+200 > maxLogText {
			t.Errorf("part %d is %d bytes quoted", i, q)
		}
	}
	if len(parts) > 100 {
		t.Errorf("%d parts", len(parts))
	}

	full, _ := stacks(maxDump)
	limit := len(full) / 2
	got, cut := stacks(limit)
	if !cut || len(got) > limit || !strings.HasSuffix(got, "\n") || !strings.HasPrefix(got, "goroutine ") {
		t.Errorf("cut %t, %d bytes", cut, len(got))
	}
}

// A stop that hangs, whatever its context, is named in the agent's log with
// the goroutines, and the service has all of it. Alone, so that the
// goroutines of other tests do not push the stop's out of the dump.
func TestStuckStopShipsGoroutines(t *testing.T) {
	inWorldAlone(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		stop := make(chan struct{})
		w.docker.mu.Lock()
		w.docker.stopHangs = map[string]chan struct{}{"ep": stop}
		w.docker.mu.Unlock()
		w.want(sample("2"))
		w.until("a stop of ep", 5*time.Minute, func() bool { return w.docker.stopsHeld == 1 })
		w.until("the goroutines sent", 5*time.Minute, func() bool {
			sent := strings.Join(w.sentLogs(agentSource), "\n")
			return strings.Contains(sent, "msg=\"a job of the engine has run past its limit\" about=ep what=stop") &&
				strings.Contains(sent, "(*session).Stop")
		})
		sent := w.sentLogs(agentSource)
		headers, parts := 0, 0
		for _, l := range sent {
			if strings.Contains(l, "msg=goroutines why=") {
				headers++
				// Other tests' goroutines may make it cut.
				if !strings.Contains(l, "why=\"stop ep ran past its limit\"") {
					t.Errorf("header %s", l)
				}
			}
			if strings.Contains(l, "msg=goroutines dump=1 part=") {
				parts++
			}
		}
		if headers != 1 || parts == 0 || !strings.HasSuffix(sentLine(sent, "msg=goroutines why="), " parts="+strconv.Itoa(parts)) {
			t.Errorf("%d dumps, %d parts sent", headers, parts)
		}
		w.docker.mu.Lock()
		w.docker.stopHangs = nil
		w.docker.mu.Unlock()
		close(stop)
		w.until("version 2", 10*time.Minute, func() bool { return w.runs("ep", "2") })
	})
}

// sentLine returns the first line that has text, or "".
func sentLine(lines []string, text string) string {
	for _, l := range lines {
		if strings.Contains(l, text) {
			return l
		}
	}
	return ""
}

// A loop that is stuck in a call to Docker that ignores its context is
// reported to the service until it moves again. Alone, as above.
func TestStuckLoopIsReported(t *testing.T) {
	inWorldAlone(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		hang := make(chan struct{})
		w.docker.mu.Lock()
		w.docker.networksHang = hang
		w.docker.mu.Unlock()
		w.until("the problem reported", stallAfter+3*time.Minute, func() bool {
			st := w.fleet.Status()
			return st != nil && strings.Contains(st.AgentProblem, "while "+phaseStep)
		})
		w.until("the goroutines sent", time.Minute, func() bool {
			sent := strings.Join(w.sentLogs(agentSource), "\n")
			return strings.Contains(sent, "the engine's loop is stuck") && strings.Contains(sent, "(*session).Networks")
		})
		w.docker.mu.Lock()
		w.docker.networksHang = nil
		w.docker.mu.Unlock()
		close(hang)
		w.until("the problem gone", 3*time.Minute, func() bool { return w.fleet.Status().AgentProblem == "" })
		if !strings.Contains(w.log(), "the engine's loop moves again") {
			t.Error("not logged that the loop moves again")
		}
	})
}

// The goroutines asked for go into the agent's own log, which is sent.
func TestDumpGoroutines(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		w.start(0)
		w.until("a report", time.Minute, func() bool { return w.fleet.Status() != nil })
		w.agent.DumpGoroutines("SIGUSR1")
		w.until("the goroutines sent", 5*time.Minute, func() bool {
			sent := strings.Join(w.sentLogs(agentSource), "\n")
			return strings.Contains(sent, "level=INFO msg=goroutines why=SIGUSR1") && strings.Contains(sent, "(*engine).run")
		})
	})
}

// A loop stuck for restartAfter has the agent end to start again: the
// goroutines, once, and why are in the log that the service has, the audit
// trail says so, and the containers and their jobs keep running. The next
// start counts neither toward the trial of a release in progress nor as a
// crash, once the program noted the end as clean.
func TestStuckLoopRestarts(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		hang := make(chan struct{})
		w.docker.mu.Lock()
		w.docker.networksHang = hang
		w.docker.mu.Unlock()
		began := time.Now()
		time.Sleep(time.Minute)
		// Stuck, so the engine cannot end the trial.
		if err := w.agent.store.update(func(s *State) { s.Trial = &Trial{Key: planKey(s.Desired)} }); err != nil {
			t.Fatal(err)
		}
		var x Exit
		select {
		case x = <-w.agent.Exits():
		case <-time.After(restartAfter + 2*time.Minute):
			t.Fatal("no restart")
		}
		if took := time.Since(began); x.Code != ExitStuck || took < restartAfter || !strings.Contains(x.Why, "stuck while "+phaseStep) {
			t.Errorf("exit %+v after %s", x, took)
		}
		sent := strings.Join(w.sentLogs(agentSource), "\n")
		if !strings.Contains(sent, `level=ERROR msg="restarting htc-zygote, as its engine's loop is stuck"`) || dumps(sent) != 1 {
			t.Errorf("not sent before the end, or not one dump:\n%s", sent)
		}
		w.recorded("agent.restarted agent its engine's loop was stuck while " + phaseStep)
		if tr := w.agent.store.get().Trial; tr == nil || tr.Excused != 1 || tr.Starts != 0 {
			t.Errorf("trial %+v", tr)
		}

		// As the program and then systemd do.
		w.agent.EndsCleanly()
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
		if r, _ := readRuns(w.cfg); len(r.Unclean) != 0 {
			t.Errorf("the restart counts as a crash: %v", r.Unclean)
		}
		time.Sleep(time.Minute)
		w.docker.mu.Lock()
		if w.docker.running("ep") == nil || w.docker.jobs() != 1 {
			t.Errorf("the restart stopped ep or its job: %s", strings.Join(w.docker.log, ", "))
		}
		w.docker.mu.Unlock()
		w.notRecorded("jobs.held", "jobs.stopped")
	})
}

// A start after the agent restarted itself does not count toward the trial
// of a release; the next does.
func TestRestartIsExcusedFromTheTrial(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.end()
		st, err := openStore(w.cfg.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.update(func(s *State) { s.Trial = &Trial{Key: planKey(s.Desired)} }); err != nil {
			t.Fatal(err)
		}
		if err := st.update(excuseStart); err != nil {
			t.Fatal(err)
		}
		trial := func() Trial {
			w.t.Helper()
			s := w.agent.store.get()
			if s.Trial == nil {
				t.Fatal("no trial")
			}
			return *s.Trial
		}
		w.start(0)
		synctest.Wait()
		if tr := trial(); tr.Starts != 0 || tr.Excused != 0 {
			t.Errorf("after the restart: %+v", tr)
		}
		w.end()
		w.start(0)
		synctest.Wait()
		if tr := trial(); tr.Starts != 1 {
			t.Errorf("after the next start: %+v", tr)
		}
	})
}
