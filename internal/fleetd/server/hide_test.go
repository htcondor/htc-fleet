package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/store"
)

// listed are the ids of the machines that a list of the web interface has.
func listed(p *browser, path string) []string {
	p.f.t.Helper()
	var out struct{ Machines []webHost }
	p.get(path, &out)
	ids := []string{}
	for _, m := range out.Machines {
		ids = append(ids, m.ID)
	}
	return ids
}

// active are the ids of the machines in what fleet activity says.
func active(p *browser, path string, body any) []string {
	p.f.t.Helper()
	var out struct{ Machines []webActivityMachine }
	if body == nil {
		p.get(path, &out)
	} else {
		p.expect(http.StatusOK, "POST", path, body, &out)
	}
	ids := []string{}
	for _, m := range out.Machines {
		ids = append(ids, m.ID)
	}
	return ids
}

func TestHiddenMachine(t *testing.T) { synctest.Test(t, testHiddenMachine) }

// Staff hide a revoked machine. Lists and queries leave it out unless asked,
// its page still opens, and every leaderboard counts what it did as before.
func testHiddenMachine(t *testing.T) {
	p := newPublicFleet(t)
	f, olive, stan := p.f, p.olive, p.stan
	gone, kept := p.hosts[0].Token.HostID, p.hosts[1].Token.HostID
	hide := func(hidden bool) map[string]any { return map[string]any{"hidden": hidden} }

	// Only a revoked machine, and only by staff.
	if text := stan.expect(http.StatusConflict, "POST", "/machines/"+gone+"/hidden", hide(true), nil); !strings.Contains(text, "not_revoked") {
		t.Errorf("an active machine: %s", text)
	}
	olive.post("/machines/"+gone+"/revoke", map[string]any{})
	olive.expect(http.StatusForbidden, "POST", "/machines/"+gone+"/hidden", hide(true), nil)
	stan.expect(http.StatusConflict, "POST", "/machines/"+gone+"/hidden", hide(false), nil)

	boards := []string{"/leaderboard", "/leaderboard?period=all&by=cpu", "/leaderboard/teams?unit=teams", "/leaderboard/teams?unit=teams&period=all",
		"/leaderboard/teams?unit=institutions&by=cpu", "/leaderboard/hours?by=cpu", "/leaderboard/hours?unit=institutions"}
	before := map[string]string{}
	for _, b := range boards {
		before[b] = stan.expect(http.StatusOK, "GET", b, nil, nil)
	}
	_, public := f.publicBoard("unit=institutions&by=cpu")

	stan.post("/machines/"+gone+"/hidden", hide(true))
	stan.expect(http.StatusConflict, "POST", "/machines/"+gone+"/hidden", hide(true), nil)

	for _, b := range boards {
		if got := stan.expect(http.StatusOK, "GET", b, nil, nil); got != before[b] {
			t.Errorf("%s changed:\n got %s\nwant %s", b, got, before[b])
		}
	}
	// The public leaderboard keeps an answer for a while.
	time.Sleep(publicBoardFor + time.Second)
	if _, got := f.publicBoard("unit=institutions&by=cpu"); got != public {
		t.Errorf("the public leaderboard changed:\n got %s\nwant %s", got, public)
	}

	hiddenLeftOut(t, f, olive, stan, gone, kept)

	// And back.
	stan.post("/machines/"+gone+"/hidden", hide(false))
	if ids := listed(stan, "/fleet"); !slices.Contains(ids, gone) {
		t.Errorf("listed again: %v", ids)
	}
	if m := stan.machine(gone); m.HiddenAt != nil {
		t.Errorf("listed again: %+v", m)
	}
	if got := f.audit(store.AuditFilter{HostID: gone, Events: []string{store.MachineShown.Name}}); len(got) != 1 ||
		got[0].Actor.Principal != stan.who.Principal {
		t.Errorf("%+v", got)
	}
}

// hiddenLeftOut checks that the lists leave out the hidden machine gone, of
// olive, unless asked, and still have kept, and that its page opens.
func hiddenLeftOut(t *testing.T, f *fleet, olive, stan *browser, gone, kept string) {
	t.Helper()
	if ids := listed(stan, "/fleet"); slices.Contains(ids, gone) || !slices.Contains(ids, kept) {
		t.Errorf("the fleet: %v", ids)
	}
	var all struct{ Machines []webHost }
	stan.get("/fleet?hidden=1", &all)
	i := slices.IndexFunc(all.Machines, func(m webHost) bool { return m.ID == gone })
	if i < 0 || all.Machines[i].HiddenAt == nil || all.Machines[i].State.Key != "revoked" {
		t.Errorf("the fleet with the hidden machines: %+v", all.Machines)
	}
	if ids := listed(olive, "/machines"); slices.Contains(ids, gone) || !slices.Contains(ids, kept) {
		t.Errorf("the owner's machines: %v", ids)
	}
	if ids := active(stan, "/fleet/activity?period=7d", nil); slices.Contains(ids, gone) || !slices.Contains(ids, kept) {
		t.Errorf("fleet activity: %v", ids)
	}
	if ids := active(stan, "/fleet/activity?period=7d&hidden=1", nil); !slices.Contains(ids, gone) {
		t.Errorf("fleet activity with the hidden machines: %v", ids)
	}
	if ids := active(stan, "/fleet/activity", map[string]any{"period": "7d", "hosts": []string{gone}}); !slices.Equal(ids, []string{gone}) {
		t.Errorf("the activity of the hidden machine, named: %v", ids)
	}
	if ids := active(olive, "/machines/activity?period=7d", nil); slices.Contains(ids, gone) {
		t.Errorf("the owner's activity: %v", ids)
	}

	// Its page opens, for staff and for its owner.
	if m := stan.machine(gone); m.HiddenAt == nil || m.RevokedAt == nil {
		t.Errorf("%+v", m)
	}
	if m := olive.machine(gone); m.HiddenAt == nil {
		t.Errorf("the owner: %+v", m)
	}

	// A tool lists what the pages list, and finds the machine by its id.
	r := f.reader(stan)
	list, err := r.Machines(t.Context(), false)
	if err != nil || slices.Contains(ids(list), gone) || !slices.Contains(ids(list), kept) {
		t.Errorf("a tool's list: %v, %v", ids(list), err)
	}
	if m, err := r.Find(t.Context(), gone); err != nil || m.HiddenAt == nil || m.ID != gone {
		t.Errorf("a tool finds %+v, %v", m, err)
	}
	if _, err := r.Find(t.Context(), "olives-laptop"); err == nil {
		t.Error("a tool found the hidden machine by its name")
	}

	if got := f.audit(store.AuditFilter{HostID: gone, Events: []string{store.MachineHidden.Name}}); len(got) != 1 ||
		got[0].Actor.Principal != stan.who.Principal {
		t.Errorf("%+v", got)
	}
}

// An app lists no hidden machine, but reads it by its id.
func TestMCPHiddenMachine(t *testing.T) {
	v := newVisible(t)
	v.stan.post("/machines/"+v.theirs+"/revoke", map[string]any{})
	v.stan.post("/machines/"+v.theirs+"/hidden", map[string]any{"hidden": true})
	var list mcpListOut
	if e := call(t, v.asStan, "list_machines", nil, &list); e != "" || list.Total != 2 ||
		slices.ContainsFunc(list.Machines, func(m mcpMachineSummary) bool { return m.ID == v.theirs }) {
		t.Errorf("%s %+v", e, list)
	}
	var m mcpMachineOut
	if e := call(t, v.asStan, "get_machine", map[string]any{"id": v.theirs}, &m); e != "" || m.ID != v.theirs || m.HiddenAt == nil {
		t.Errorf("%s %+v", e, m)
	}
}
