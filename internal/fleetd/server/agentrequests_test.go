package server

import (
	"net/http"
	"net/url"
	"testing"
	"testing/synctest"

	"github.com/htcondor/htc-fleet/api"
)

// Staff's requests of a machine's htc-zygote reach it through the long poll,
// each with its own ID, until it says that it carried them out; the audit log
// has who asked and that it was done. Its owner may not ask.
func TestAgentRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPolling(t)
		report := func(d *api.Desired, done *api.RequestsDone) {
			t.Helper()
			s, err := p.h.StatusFor(d)
			if err != nil {
				t.Fatal(err)
			}
			s.Requests = done
			if err := p.h.Report(t.Context(), s); err != nil {
				t.Fatal(err)
			}
		}
		report(p.d, &api.RequestsDone{})
		ownerMayNotAsk(t, p)

		c := p.wait(p.h, p.d.Generation)
		p.stan.post("/machines/"+p.id+"/htc-zygote/goroutines", map[string]any{})
		a := get(t, c)
		if a.err != nil || a.d == nil || a.d.DumpGoroutines == "" || a.d.RestartHTCZygote != "" || a.d.Release == nil {
			t.Fatalf("%+v %v", a.d, a.err)
		}
		dump := a.d.DumpGoroutines
		if m := p.stan.machine(p.id); m.AgentRequests.Goroutines == nil {
			t.Error("not shown as asked")
		}
		p.stan.post("/machines/"+p.id+"/htc-zygote/restart", map[string]any{})
		d := p.desired(p.h)
		if d.DumpGoroutines != dump || d.RestartHTCZygote == "" || d.RestartHTCZygote == dump {
			t.Fatalf("%+v", d)
		}
		restart := d.RestartHTCZygote
		// Asked again before they are done: those asked stand, so that their
		// completion is recorded and the host restarts once.
		p.stan.post("/machines/"+p.id+"/htc-zygote/goroutines", map[string]any{})
		p.stan.post("/machines/"+p.id+"/htc-zygote/restart", map[string]any{})
		if again := p.desired(p.h); again.DumpGoroutines != dump || again.RestartHTCZygote != restart || again.Generation != d.Generation {
			t.Fatalf("asked again: %+v", again)
		}

		// Done: the service leaves them out, and is back where it was.
		c = p.wait(p.h, d.Generation)
		report(d, &api.RequestsDone{DumpGoroutines: dump, RestartHTCZygote: restart})
		a = get(t, c)
		if a.err != nil || a.d == nil || a.d.DumpGoroutines != "" || a.d.RestartHTCZygote != "" || a.d.Generation != p.d.Generation {
			t.Fatalf("after: %+v %v", a.d, a.err)
		}
		if m := p.stan.machine(p.id); m.AgentRequests.Goroutines != nil || m.AgentRequests.Restart != nil {
			t.Errorf("still asked: %+v", m.AgentRequests)
		}
		// Saying so again changes nothing.
		report(a.d, &api.RequestsDone{DumpGoroutines: dump, RestartHTCZygote: restart})

		auditedOnce(t, p, map[string]string{
			"fleet.machine.goroutines_asked": "stan", "fleet.machine.htc_zygote_restart_asked": "stan",
			"fleet.machine.goroutines_written": "one", "fleet.machine.htc_zygote_restarted": "one",
		})
	})
}

// auditedOnce checks that the machine's audit log has each event once, by
// whom it names.
func auditedOnce(t *testing.T, p *polling, want map[string]string) {
	t.Helper()
	page := p.stan.auditPage("/machines/"+p.id+"/audit", url.Values{"source": {"service"}})
	seen := map[string]int{}
	for _, e := range page.Entries {
		if who, ok := want[e.Event]; ok {
			seen[e.Event]++
			if e.Who != who && (e.WhoPerson == nil || e.WhoPerson.Name != who) {
				t.Errorf("%s by %q", e.Event, e.Who)
			}
		}
	}
	for event := range want {
		if seen[event] != 1 {
			t.Errorf("%d of %s", seen[event], event)
		}
	}
}

// ownerMayNotAsk checks that staff see that nothing is asked, and that the
// machine's owner neither sees nor makes requests.
func ownerMayNotAsk(t *testing.T, p *polling) {
	t.Helper()
	m := p.stan.machine(p.id)
	if m.AgentRequests == nil || !m.AgentRequests.Known || m.AgentRequests.Goroutines != nil || m.AgentRequests.Restart != nil {
		t.Fatalf("before: %+v", m.AgentRequests)
	}
	if m.State.Key != "running" {
		t.Fatalf("state %+v", m.State)
	}
	if owner := p.olive.machine(p.id); owner.AgentRequests != nil {
		t.Error("the owner sees staff's requests")
	}
	for _, path := range []string{"/htc-zygote/goroutines", "/htc-zygote/restart"} {
		if status, _ := p.olive.request("POST", webPrefix+"/machines/"+p.id+path, map[string]any{}); status != http.StatusForbidden {
			t.Errorf("the owner asked %s: %d", path, status)
		}
	}
}

// A machine whose htc-zygote does not know staff's requests is shown so.
func TestAgentRequestsUnknown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPolling(t)
		s, err := p.h.StatusFor(p.d)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.h.Report(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		if m := p.stan.machine(p.id); m.AgentRequests == nil || m.AgentRequests.Known {
			t.Errorf("%+v", m.AgentRequests)
		}
	})
}

// Without a usable configuration, a machine still gets staff's requests, with
// what it was told last; once they are done, the service cannot say.
func TestAgentRequestsWithoutConfiguration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPolling(t)
		p.srv.snap.Store(nil)
		_, err := p.h.Desired(t.Context(), "", 0)
		wantCode(t, err, http.StatusServiceUnavailable, errUnavailableNow)

		p.stan.post("/machines/"+p.id+"/htc-zygote/restart", map[string]any{})
		d := p.desired(p.h)
		if d.RestartHTCZygote == "" || d.Release == nil || d.Release.Digest() != p.d.Release.Digest() {
			t.Fatalf("%+v", d)
		}
		s, err := p.h.StatusFor(d)
		if err != nil {
			t.Fatal(err)
		}
		s.Requests = &api.RequestsDone{RestartHTCZygote: d.RestartHTCZygote}
		if err := p.h.Report(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		_, err = p.h.Desired(t.Context(), "", 0)
		wantCode(t, err, http.StatusServiceUnavailable, errUnavailableNow)
		auditedOnce(t, p, map[string]string{"fleet.machine.htc_zygote_restart_asked": "stan", "fleet.machine.htc_zygote_restarted": "one"})
	})
}
