package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
	"github.com/htcondor/htc-fleet/release"
)

// usernsRelease is release r 2, whose AppArmor profile has the rule for user
// namespaces: htc-zygote before v0.1.0-rc.19 cannot load it on Ubuntu 22.04.
func usernsRelease() *release.Release {
	r := testRelease("2")
	r.Components[0].AppArmor = "profile htc-x {\n  file,\n  userns,\n}\n"
	return r
}

// A machine whose htc-zygote is older than its release needs keeps what it
// runs, and its state says so and what to do, ahead of the failures that it
// causes. The log says it once.
func TestOutdatedZygote(t *testing.T) {
	f, _, logs := packageFleet(t, withRepository)
	stan := f.staff()
	type machine struct {
		h                   *testhost.Host
		system, updates, at string
	}
	machines := map[string]*machine{
		"deb":     {system: "Ubuntu 22.04.5 LTS", updates: api.SelfUpdatePackage, at: "v0.1.0-rc.18"},
		"rpm":     {system: "Rocky Linux 9.4 (Blue Onyx)", updates: api.SelfUpdatePackage, at: "v0.1.0-rc.18"},
		"which":   {system: "Gentoo Linux", updates: api.SelfUpdatePackage, at: "v0.1.0-rc.18"},
		"off":     {system: "Debian GNU/Linux 12 (bookworm)", updates: api.SelfUpdateOff, at: "v0.1.0-rc.2"},
		"self":    {system: "Ubuntu 22.04.5 LTS", updates: api.SelfUpdateOn, at: "v0.1.0-rc.18"},
		"current": {system: "Ubuntu 22.04.5 LTS", updates: api.SelfUpdatePackage, at: "v0.1.0-rc.19"},
		"final":   {system: "Ubuntu 22.04.5 LTS", updates: api.SelfUpdatePackage, at: "v0.1.0"},
		"dev":     {system: "Ubuntu 22.04.5 LTS", updates: api.SelfUpdatePackage, at: "v0.1.0-rc.18-3-gabcdef0"},
	}
	before := map[string]string{}
	for name, m := range machines {
		m.h = f.joined(stan, name)
		m.h.Machine.OS = m.system
		if name == "off" {
			m.h.PackageUpdates = true
		}
		f.report(m.h, m.updates, m.at, "")
		before[name] = f.desired(m.h).Release.Digest()
	}
	f.commit(map[string]any{"releases/2.json": usernsRelease(),
		"profiles/default.json": profile{"release": "r/2", "values": profile{"a": "a1"}, "owner_may_set": []string{"b"}}})
	f.srv.Sync(t.Context())

	apt := "sudo curl -fsSLo /etc/apt/sources.list.d/htc-fleet.sources " + f.url + "/repo/htc-fleet.sources && " +
		"sudo apt-get update && sudo apt-get install --only-upgrade htc-zygote"
	dnf := "sudo curl -fsSL --create-dirs -o /etc/pki/rpm-gpg/RPM-GPG-KEY-htc-fleet " + f.url + "/repo/htc-fleet-packages.asc && sudo curl -fsSLo /etc/yum.repos.d/htc-fleet.repo " + f.url + "/repo/htc-fleet.repo && sudo dnf upgrade --refresh htc-zygote"
	tooOld := func(at string) string {
		return "Its htc-zygote (" + at + ") is older than r 2 needs (v0.1.0-rc.19). "
	}
	const kept = " Until then it keeps its previous configuration."
	for name, want := range map[string]struct{ text, command string }{
		"deb":   {tooOld("v0.1.0-rc.18") + "It does not update itself. On the machine, run: " + apt + kept, apt},
		"rpm":   {tooOld("v0.1.0-rc.18") + "It does not update itself. On the machine, run: " + dnf + kept, dnf},
		"which": {"", apt + " (Debian or Ubuntu), or " + dnf + " (RHEL, Fedora or Rocky)"},
		"off":   {tooOld("v0.1.0-rc.2") + "Its own settings keep it from updating itself. On the machine, run: " + apt + kept, apt},
		"self":  {tooOld("v0.1.0-rc.18") + "It updates itself to v1.2.3." + kept, ""},
	} {
		h := machines[name].h
		if d := f.desired(h); d.Release.Digest() != before[name] {
			t.Errorf("%s was sent a release that it runs badly", name)
		}
		m := stan.machine(h.Token.HostID)
		if m.State.Key != stateOutdated || m.State.Tone != "busy" || want.text != "" && m.State.Text != want.text {
			t.Errorf("%s: %+v\nwant %q", name, m.State, want.text)
		}
		if m.ZygoteCommand != want.command || m.MinZygote != "v0.1.0-rc.19" {
			t.Errorf("%s: command %q, minimum %q", name, m.ZygoteCommand, m.MinZygote)
		}
		if m.Held != "r 2 because its htc-zygote ("+machines[name].at+") is older than it needs (v0.1.0-rc.19)" {
			t.Errorf("%s: held %q", name, m.Held)
		}
	}
	// At or above the minimum, or of a version that is not a release's, a
	// machine is sent the release.
	for _, name := range []string{"current", "final", "dev"} {
		h := machines[name].h
		if d := f.desired(h); d.Release.Digest() == before[name] {
			t.Errorf("%s was not sent the release", name)
		}
		f.report(h, machines[name].updates, machines[name].at, "")
		if m := stan.machine(h.Token.HostID); m.State.Key == stateOutdated || m.ZygoteCommand != "" {
			t.Errorf("%s: %+v, command %q", name, m.State, m.ZygoteCommand)
		}
	}

	// What it causes comes after.
	deb := machines["deb"].h
	s, err := deb.StatusFor(f.desired(deb))
	if err != nil {
		t.Fatal(err)
	}
	s.Refused, s.RolledBack = "the profile does not load", true
	s.Components = []api.ComponentStatus{{Name: "main", State: "failed", Error: "apparmor_parser: syntax error"}}
	if err := deb.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if m := stan.machine(deb.Token.HostID); m.State.Key != stateOutdated {
		t.Errorf("a failing machine: %+v", m.State)
	}
	f.report(deb, api.SelfUpdatePackage, "v0.1.0-rc.18", "")

	// Once in the log for each machine, however often it reports.
	for range 3 {
		f.report(deb, api.SelfUpdatePackage, "v0.1.0-rc.18", "")
	}
	if n := strings.Count(logs.String(), "host="+deb.Token.HostID+" label=deb zygote=v0.1.0-rc.18"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, logs)
	}
	// Updated, it is sent the release.
	f.report(deb, api.SelfUpdatePackage, "v0.1.0-rc.19", "")
	if d := f.desired(deb); d.Release.Digest() == before["deb"] {
		t.Error("the updated machine was not sent the release")
	}
	if m := stan.machine(deb.Token.HostID); m.State.Key == stateOutdated || m.Held != "" {
		t.Errorf("updated: %+v, held %q", m.State, m.Held)
	}
}

// A machine that lacks a feature of its release needs an update too.
func TestLackingAFeatureIsOutdated(t *testing.T) {
	f := newFleet(t, withUpdate)
	stan := f.staff()
	old := f.joined(stan, "old")
	old.Features = nil
	f.report(old, api.SelfUpdatePackage, "v0.1.0-rc.13", "")
	r := knobRelease()
	r.Components[0].Report = []string{"report"}
	f.commit(map[string]any{"releases/k1.json": r, "profiles/default.json": nil, "profiles/default.conf": "FLEET_RELEASE = k/1\n"})
	f.srv.Sync(t.Context())
	m := stan.machine(old.Token.HostID)
	if m.State.Key != stateOutdated || !strings.HasPrefix(m.State.Text, "Its htc-zygote is too old for k 1. It does not update itself.") ||
		m.MinZygote != "v0.1.0-rc.14" {
		t.Errorf("%+v, minimum %q", m.State, m.MinZygote)
	}
}

func TestPackageKind(t *testing.T) {
	for system, want := range map[string]string{
		"Ubuntu 22.04.5 LTS":                      builds.Deb,
		"Debian GNU/Linux 12 (bookworm)":          builds.Deb,
		"Linux Mint 22":                           builds.Deb,
		"Pop!_OS 22.04 LTS":                       builds.Deb,
		"Rocky Linux 9.4 (Blue Onyx)":             builds.RPM,
		"AlmaLinux 9.5 (Teal Serval)":             builds.RPM,
		"Red Hat Enterprise Linux 9.4 (Plow)":     builds.RPM,
		"CentOS Stream 9":                         builds.RPM,
		"Fedora Linux 41 (Workstation Edition)":   builds.RPM,
		"Amazon Linux 2023.6.20241212":            builds.RPM,
		"openSUSE Tumbleweed":                     "",
		"Arch Linux":                              "",
		"":                                        "",
		"Debianish but not quite (Rockyfication)": "",
	} {
		if got := packageKind(system); got != want {
			t.Errorf("%q: %q, want %q", system, got, want)
		}
	}
}

func TestOutdatedNotes(t *testing.T) {
	var n outdatedNotes
	out := webState{Key: stateOutdated, Text: "a"}
	if !n.note("h", out) || n.note("h", out) {
		t.Error("an outdated machine is noted once")
	}
	if !n.note("h", webState{Key: stateOutdated, Text: "b"}) {
		t.Error("a new text is noted")
	}
	if n.note("h", webState{Key: "running"}) || !n.note("h", out) {
		t.Error("a machine that is outdated again is noted again")
	}
}

// While a machine's htc-zygote is older than the release it runs needs, what
// it says is a problem shows as needing an update. What it said before stays.
func TestOutdatedActivity(t *testing.T) { synctest.Test(t, testOutdatedActivity) }

func testOutdatedActivity(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	h := f.joined(stan, "a")
	time.Sleep(time.Hour)
	h.Machine.OS = "Ubuntu 24.04.1 LTS"
	f.report(h, api.SelfUpdatePackage, "v0.1.0-rc.19", "")
	before := f.desired(h).Release.Digest()
	f.commit(map[string]any{"releases/2.json": usernsRelease(), "profiles/default.json": profile{"release": "r/2"}})
	f.srv.Sync(t.Context())
	if f.desired(h).Release.Digest() == before {
		t.Fatal("the machine was not sent r 2")
	}
	f.report(h, api.SelfUpdatePackage, "v0.1.0-rc.19", "")
	start := time.Now().Add(-30 * time.Minute)
	problem := func(first int64, from time.Duration) {
		t.Helper()
		b := api.ActivityBatch{StreamID: "s", First: first, Records: []api.ActivityRecord{{Interval: &api.ActivityInterval{
			Start: start.Add(from), End: start.Add(from + 10*time.Minute), State: api.ActivityProblem, Why: "the release does not start"}}}}
		if _, err := h.SendActivity(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	problem(1, 0)
	// Its package is put back to an older one.
	f.report(h, api.SelfUpdatePackage, "v0.1.0-rc.18", "")
	problem(2, 10*time.Minute)

	var got machineActivity
	stan.expect(http.StatusOK, "GET", "/machines/"+h.Token.HostID+"/activity?period=24h", nil, &got)
	var states []string
	for _, sp := range got.Spans {
		states = append(states, sp.State)
	}
	if !slices.Equal(states, []string{stateOff, api.ActivityProblem, stateOutdated, stateOff}) {
		t.Errorf("spans %+v", got.Spans)
	}
	if got.Totals.States[stateOutdated] != 600 || got.Totals.States[api.ActivityProblem] != 600 {
		t.Errorf("totals %+v", got.Totals.States)
	}
}
