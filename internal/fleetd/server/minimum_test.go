package server

import (
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

// FLEET_MINIMUM_VERSION goes to machines with what they run, and shows on
// the Configuration page. A commit whose profiles name a release below it is
// refused. A machine's refusal of a release below its minimum shows on its
// page.
func TestMinimumVersion(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	h := f.joined(stan, "one")
	if d := f.desired(h); d.MinimumVersion != "" {
		t.Errorf("a minimum without one: %q", d.MinimumVersion)
	}
	f.commit(map[string]any{
		"releases/v1.2.0.json":  testRelease("v1.2.0"),
		"releases/v1.3.0.json":  testRelease("v1.3.0"),
		"profiles/default.json": nil,
		"profiles/other.json":   nil,
		"fleet.json":            nil,
		"profiles/default.conf": "FLEET_RELEASE = r\nA = a1\n",
		"fleet.conf":            "FLEET_DEFAULT_PROFILE = default\nFLEET_RELEASE_VERSION = v1.3.0\nFLEET_MINIMUM_VERSION = v1.3.0\n",
	})
	f.srv.Sync(t.Context())
	var c struct {
		Bad     string `json:"refused_commit"`
		Reason  string `json:"refused_reason"`
		Minimum string `json:"minimum_version"`
	}
	stan.get("/configuration", &c)
	if c.Bad != "" || c.Minimum != "v1.3.0" {
		t.Fatalf("%+v", c)
	}
	d := f.desired(h)
	if d.MinimumVersion != "v1.3.0" {
		t.Errorf("desired minimum %q", d.MinimumVersion)
	}
	if r, err := release.Open(d.Release, f.srv.cfg.Keys()); err != nil || r.Version != "v1.3.0" {
		t.Fatalf("%v %+v", err, r)
	}

	bad := f.commit(map[string]any{"profiles/old.conf": "FLEET_RELEASE = r/v1.2.0\n"})
	f.srv.Sync(t.Context())
	stan.get("/configuration", &c)
	if c.Bad != bad || !strings.Contains(c.Reason, "profiles/old.conf: release r/v1.2.0: version v1.2.0 is below the minimum version v1.3.0") {
		t.Fatalf("%+v", c)
	}

	s, err := h.StatusFor(d)
	if err != nil {
		t.Fatal(err)
	}
	s.Refused = "release r v1.2.0 is refused: version v1.2.0 is below the minimum version v1.3.0 that this machine accepts for r"
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if m := stan.machine(h.Token.HostID); m.State.Key != "refused" || !strings.Contains(m.State.Text, "below the minimum version v1.3.0") {
		t.Errorf("machine = %+v", m.State)
	}
}

// A release with a minimum version goes only to machines that know it.
func TestMinimumVersionNeedsTheFeature(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	old := f.joined(stan, "old")
	old.Features = slices.DeleteFunc(slices.Clone(release.Features), func(s string) bool { return s == release.FeatureMinimum })
	f.report(old, api.SelfUpdateOn, "v1", "")
	r := testRelease("v1.3.0")
	r.MinimumVersion = "v1.3.0"
	f.commit(map[string]any{"releases/v1.3.0.json": r, "profiles/default.json": profile{"release": "r/v1.3.0", "values": profile{"a": "a1"}}})
	f.srv.Sync(t.Context())
	if m := stan.machine(old.Token.HostID); m.Held != "r v1.3.0 because its htc-zygote is too old for it" {
		t.Errorf("held %q", m.Held)
	}
	old.Features = release.Features
	f.report(old, api.SelfUpdateOn, "v1", "")
	if d := f.desired(old); d.Release == nil {
		t.Error("no release")
	} else if got, err := release.Open(d.Release, f.srv.cfg.Keys()); err != nil || got.MinimumVersion != "v1.3.0" {
		t.Errorf("%v %+v", err, got)
	}
}

// A machine held on what it was told before is sent FLEET_MINIMUM_VERSION
// with it.
func TestMinimumVersionWhileHeld(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	old := f.joined(stan, "old")
	old.Features = slices.DeleteFunc(slices.Clone(release.Features), func(s string) bool { return s == release.FeatureMinimum })
	f.report(old, api.SelfUpdateOn, "v1", "")
	before := f.desired(old)
	if before.Release == nil {
		t.Fatal("no release")
	}
	r := testRelease("v1.3.0")
	r.MinimumVersion = "v1.3.0"
	f.commit(map[string]any{
		"releases/v1.3.0.json":  r,
		"profiles/default.json": nil,
		"profiles/other.json":   nil,
		"fleet.json":            nil,
		"profiles/default.conf": "FLEET_RELEASE = r\nA = a1\n",
		"fleet.conf":            "FLEET_DEFAULT_PROFILE = default\nFLEET_RELEASE_VERSION = v1.3.0\nFLEET_MINIMUM_VERSION = v1.3.0\n",
	})
	f.srv.Sync(t.Context())
	if m := stan.machine(old.Token.HostID); m.Held != "r v1.3.0 because its htc-zygote is too old for it" {
		t.Fatalf("held %q", m.Held)
	}
	d := f.desired(old)
	if d.MinimumVersion != "v1.3.0" || d.Release == nil || d.Release.Digest() != before.Release.Digest() {
		t.Errorf("minimum %q, release %v", d.MinimumVersion, d.Release != nil)
	}
}
