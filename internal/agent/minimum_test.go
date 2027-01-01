package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

// Each minimum only rises; the service's is lowered to what runs, per
// release name, and the signed one is not.
func TestMinimumsOnlyRise(t *testing.T) {
	var m Minimums
	m = m.signed("a", "v1.2.0")
	m = m.signed("a", "v1.1.0") // lower: kept as it was
	m = m.signed("a", "")
	m = m.signed("b", "v0.9.0")
	if m.Signed["a"] != "v1.2.0" || m.Signed["b"] != "v0.9.0" {
		t.Errorf("signed %v", m.Signed)
	}
	// A release that names a higher minimum raises it, whatever its own
	// version: an older release may be signed later with a higher one.
	if m = m.signed("a", "v1.2.5"); m.Signed["a"] != "v1.2.5" {
		t.Errorf("signed %v", m.Signed)
	}

	// The service's minimum never excludes what runs.
	m = m.fleet("v2.0.0", "a", "v1.3.0", "v1.0.0")
	if m.Fleet["a"] != "v1.3.0" || m.Update != "v1.0.0" {
		t.Errorf("capped: %+v", m)
	}
	m = m.fleet("v1.1.0", "a", "v1.3.0", "v1.0.0")
	if m.Fleet["a"] != "v1.3.0" || m.Update != "v1.0.0" {
		t.Errorf("lowered: %+v", m)
	}
	m = m.fleet("v2.0.0", "a", "v1.4.0-rc.1", "v1.1.0")
	if m.Fleet["a"] != "v1.4.0-rc.1" || m.Update != "v1.1.0" {
		t.Errorf("raised: %+v", m)
	}
	// What cannot be ordered, or nothing that runs, sets nothing.
	m = m.fleet("v2.0.0", "c", "dev", "dev")
	m = m.fleet("v2.0.0", "", "", "")
	if _, ok := m.Fleet["c"]; ok || m.Update != "v1.1.0" || len(m.Fleet) != 1 {
		t.Errorf("unordered: %+v", m)
	}

	// The higher of the two applies to each name alone.
	for _, c := range []struct {
		name, version, want string
	}{
		{"a", "v1.4.0-rc.1", ""},
		{"a", "v1.4.0-rc.0", "below the minimum version v1.4.0-rc.1, which this machine keeps for a (FLEET_MINIMUM_VERSION of the service)"},
		{"b", "v0.9.0", ""},
		{"b", "v0.8.0", "below the minimum version v0.9.0, which this machine keeps for b (signed in a release of b that ran here)"},
		{"b", "dev", "cannot be compared"},
		{"c", "v0.0.1", ""},
		{"c", "dev", ""},
	} {
		err := m.checkRelease(&release.Release{Name: c.name, Version: c.version})
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s %s: %v", c.name, c.version, err)
		}
	}
	if why := m.checkUpdate("v1.0.9"); !strings.Contains(why, "update v1.0.9 is refused: version v1.0.9 is below the minimum version v1.1.0") {
		t.Errorf("%q", why)
	}
	if m.checkUpdate("v1.1.0") != "" || (Minimums{}).checkUpdate("dev") != "" {
		t.Error("an update at the minimum, or with none, is refused")
	}

	// The signed minimum of htc-zygote is not lowered to what runs, and the
	// higher of the two applies to updates.
	m = m.signedUpdate("v1.3.0")
	m = m.signedUpdate("v1.2.0")
	m = m.signedUpdate("")
	if m.SignedUpdate != "v1.3.0" || m.Update != "v1.1.0" {
		t.Errorf("signed update: %+v", m)
	}
	if why := m.checkUpdate("v1.2.5"); why != "update v1.2.5 is refused: version v1.2.5 is below the minimum version v1.3.0, which this machine keeps for htc-zygote (signed in a release that ran here)" {
		t.Errorf("%q", why)
	}
	m = m.fleet("v1.4.0", "", "", "v1.5.0")
	if why := m.checkUpdate("v1.3.5"); why != "update v1.3.5 is refused: version v1.3.5 is below the minimum version v1.4.0, which this machine keeps for htc-zygote (FLEET_MINIMUM_VERSION of the service)" {
		t.Errorf("%q", why)
	}
}

// The minimums are kept with the state, across a restart, and
// UpdateMinimum reads them without the agent.
func TestMinimumsAreKept(t *testing.T) {
	cfg := DefaultPaths()
	cfg.stateDir = t.TempDir()
	st, err := openStore(cfg.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.update(func(s *State) { s.Minimums = s.Minimums.signed("a", "v1.2.0").fleet("v1.5.0", "a", "v1.3.0", "v1.4.0") }); err != nil {
		t.Fatal(err)
	}
	again, err := openStore(cfg.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if m := again.get().Minimums; m.Signed["a"] != "v1.2.0" || m.Fleet["a"] != "v1.3.0" || m.Update != "v1.4.0" {
		t.Errorf("%+v", m)
	}
	if v, err := UpdateMinimum(cfg.stateDir); err != nil || v != "v1.4.0" {
		t.Errorf("%q %v", v, err)
	}
	// UpdateMinimum is the higher of the signed one and the service's.
	if err := st.update(func(s *State) { s.Minimums = s.Minimums.signedUpdate("v1.6.0") }); err != nil {
		t.Fatal(err)
	}
	if v, err := UpdateMinimum(cfg.stateDir); err != nil || v != "v1.6.0" {
		t.Errorf("signed: %q %v", v, err)
	}
	if err := st.update(func(s *State) { s.Minimums = s.Minimums.fleet("v1.7.0", "", "", "v2.0.0") }); err != nil {
		t.Fatal(err)
	}
	if v, err := UpdateMinimum(cfg.stateDir); err != nil || v != "v1.7.0" {
		t.Errorf("the service's: %q %v", v, err)
	}
	if again, err = openStore(cfg.stateDir); err != nil || again.get().Minimums.SignedUpdate != "v1.6.0" {
		t.Errorf("%v %+v", err, again.get().Minimums)
	}
	cfg.stateDir = filepath.Join(t.TempDir(), "none")
	if v, err := UpdateMinimum(cfg.stateDir); err == nil || v != "" {
		t.Errorf("without a state: %q %v", v, err)
	}
}

// versioned is sample of a version, with a minimum version.
func versioned(version, minimum string) *release.Release {
	r := sample(version)
	r.MinimumVersion = minimum
	return r
}

// runningVersion runs r, and waits for it to run well.
func runningVersion(w *world, d api.Desired) {
	w.t.Helper()
	var r release.Release // its signature is checked by the machine
	if err := json.Unmarshal(d.Release.Payload, &r); err != nil {
		w.t.Fatal(err)
	}
	g := w.fleet.Want(d)
	if w.agent == nil {
		w.start(0)
	}
	w.until(r.Name+" "+r.Version, 2*time.Hour, func() bool { return w.runs("ep", r.Version) && w.settled(g) })
}

// A release that ran well raises the minimum of its name to its own, and a
// release below it is refused, also after a restart. A release of another
// name is not.
func TestSignedMinimum(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		runningVersion(w, api.Desired{Release: w.signed(versioned("v1.3.0", "v1.2.0"))})
		if m := w.agent.store.get().Minimums; m.Signed["sample"] != "v1.2.0" {
			t.Fatalf("%+v", m)
		}
		g := w.want(sample("v1.1.0"))
		w.until("a refusal", 10*time.Minute, w.refusedWith(g, "release sample v1.1.0 is refused: version v1.1.0 is below the minimum version v1.2.0"))
		if !w.runs("ep", "v1.3.0") {
			t.Error("a refused release stopped what ran")
		}

		// An older release signed with a higher minimum raises it.
		runningVersion(w, api.Desired{Release: w.signed(versioned("v1.2.5", "v1.2.5"))})
		g = w.want(sample("v1.2.0"))
		why := "version v1.2.0 is below the minimum version v1.2.5, which this machine keeps for sample (signed in a release of sample that ran here)"
		w.until("a refusal", 10*time.Minute, w.refusedWith(g, why))
		w.kill()
		w.start(0)
		w.until("a refusal after a restart", 10*time.Minute, w.refusedWith(g, why))

		other := sample("v0.1.0")
		other.Name = "other"
		runningVersion(w, api.Desired{Release: w.signed(other)})
	})
}

// The service's minimum is lowered to the version that runs, so what runs
// goes on; it refuses what is below, and stays after the service lowers it
// and after a restart.
func TestFleetMinimum(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.program = &Program{Version: "v1.0.0", Mode: func(context.Context) string { return api.SelfUpdateOff }}
		running := api.Desired{Release: w.signed(sample("v1.2.0"))}
		runningVersion(w, running)
		running.MinimumVersion = "v1.5.0"
		g := w.fleet.Want(running)
		w.until("the minimum", 10*time.Minute, func() bool { return w.settled(g) && w.agent.store.get().Minimums.Fleet["sample"] == "v1.2.0" })
		if m := w.agent.store.get().Minimums; m.Update != "v1.0.0" || len(m.Signed) != 0 {
			t.Errorf("%+v", m)
		}

		g = w.fleet.Want(api.Desired{Release: w.signed(sample("v1.1.0")), MinimumVersion: "v1.5.0"})
		w.until("a refusal", 10*time.Minute, w.refusedWith(g, "version v1.1.0 is below the minimum version v1.2.0, which this machine keeps for sample (FLEET_MINIMUM_VERSION of the service)"))

		// A newer release raises it as far as the service's.
		runningVersion(w, api.Desired{Release: w.signed(sample("v1.6.0")), MinimumVersion: "v1.5.0"})
		w.until("the minimum", 10*time.Minute, func() bool { return w.agent.store.get().Minimums.Fleet["sample"] == "v1.5.0" })

		// Without it, or with a lower one, the machine keeps its own.
		g = w.want(sample("v1.4.0"))
		w.until("a refusal", 10*time.Minute, w.refusedWith(g, "below the minimum version v1.5.0"))
		w.kill()
		w.start(0)
		g = w.fleet.Want(api.Desired{Release: w.signed(sample("v1.4.0")), MinimumVersion: "v1.0.0"})
		w.until("a refusal after a restart", 10*time.Minute, w.refusedWith(g, "below the minimum version v1.5.0"))
		if !w.runs("ep", "v1.6.0") {
			t.Error("what ran stopped")
		}
	})
}

// A release signed by an endorsed key raises the minimum of its own name
// alone, and not that of htc-zygote; one of a name that its key may not sign
// raises nothing.
func TestEndorsedMinimum(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		fleetKey, err := release.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		endorsed := []*release.Envelope{w.endorsement(w.signer, fleetKey.PublicKey(), nil)} // for "sample"
		r := versioned("v2.0.0", "v2.0.0")
		r.ZygoteMinimumVersion = "v3.0.0" // ignored: it is not for a name of a release
		runningVersion(w, api.Desired{Release: signedBy(t, r, fleetKey), Endorsements: endorsed})
		if m := w.agent.store.get().Minimums; m.Signed["sample"] != "v2.0.0" || len(m.Signed) != 1 || m.SignedUpdate != "" {
			t.Fatalf("%+v", m)
		}
		// Rebuilt from the release that ran well, the same way.
		dropMinimums(w)
		w.until("the minimums again", 10*time.Minute, func() bool { return w.agent.store.get().Minimums.Signed["sample"] == "v2.0.0" })
		if m := w.agent.store.get().Minimums; m.SignedUpdate != "" {
			t.Fatalf("rebuilt: %+v", m)
		}
		other := versioned("v9.0.0", "v9.0.0")
		other.Name = "other"
		g := w.fleet.Want(api.Desired{Release: signedBy(t, other, fleetKey), Endorsements: endorsed})
		w.until("a refusal", 10*time.Minute, w.refusedWith(g, "may sign only releases named sample"))
		other = sample("v0.1.0")
		other.Name = "other"
		runningVersion(w, api.Desired{Release: w.signed(other), Endorsements: endorsed})
		if m := w.agent.store.get().Minimums; len(m.Signed) != 1 {
			t.Errorf("%+v", m)
		}
		// One of the machine's own keys is held to the endorsed key's minimum
		// of sample.
		g = w.fleet.Want(api.Desired{Release: w.signed(sample("v1.9.0")), Endorsements: endorsed})
		w.until("a refusal", 10*time.Minute, w.refusedWith(g, "below the minimum version v2.0.0"))
	})
}

// An update of htc-zygote below the service's minimum is refused, and the
// service is told why.
func TestUpdateBelowTheMinimum(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.installed()
		w.program.Version = "v1.2.0"
		running(w)
		d := api.Desired{Release: w.signed(sample("1")), Update: w.update("v1.1.0", goodProgram+"v1.1.0", 0), MinimumVersion: "v1.5.0"}
		w.fleet.Offer(buildName, []byte(goodProgram+"v1.1.0"))
		w.fleet.Want(d)
		w.until("a refusal", 10*time.Minute, func() bool {
			return strings.Contains(w.fleet.Status().UpdateError, "update v1.1.0 is refused: version v1.1.0 is below the minimum version v1.2.0")
		})
		if m := w.agent.store.get().Minimums; m.Update != "v1.2.0" || len(m.Fleet) != 0 {
			t.Errorf("%+v", m)
		}
	})
}

// A package of an update below the minimum is not installed.
func TestPackageBelowTheMinimum(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		f := &fakeManager{}
		w.linuxProgram("v1.2.0", api.SelfUpdatePackage, release.RPM, f)
		running(w)
		d := w.linuxUpdate("v1.1.0", 0, release.RPM, true)
		d.MinimumVersion = "v1.2.0"
		w.fleet.Want(d)
		w.until("a refusal", 10*time.Minute, func() bool {
			return strings.Contains(w.fleet.Status().UpdateError, "update v1.1.0 is refused: version v1.1.0 is below the minimum version v1.2.0")
		})
		if got := f.installs(); len(got) != 0 {
			t.Errorf("installed %q", got)
		}
	})
}

// zygoteMinimum is sample of a version, with a minimum version of htc-zygote.
func zygoteMinimum(version, minimum string) *release.Release {
	r := sample(version)
	r.ZygoteMinimumVersion = minimum
	return r
}

// A release that ran well raises the minimum of htc-zygote to its own, even
// above the version that runs, which goes on. An update to the program that
// runs is not refused, and one below the minimum is.
func TestSignedUpdateMinimum(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.installed()
		w.program.Version = "v1.2.0"
		rel := w.signed(zygoteMinimum("1", "v1.3.0"))
		runningVersion(w, api.Desired{Release: rel})
		if m := w.agent.store.get().Minimums; m.SignedUpdate != "v1.3.0" || m.Update != "" {
			t.Fatalf("%+v", m)
		}

		g := w.fleet.Want(api.Desired{Release: rel, Update: w.update("v1.2.0", goodProgram+"v1", 1)})
		w.until("the update of what runs", 10*time.Minute, func() bool {
			return w.settled(g) && w.agent.store.get().UpdateEpoch == 1
		})
		if why := w.fleet.Status().UpdateError; why != "" {
			t.Errorf("the program that runs: %q", why)
		}

		w.fleet.Offer(buildName, []byte(goodProgram+"v1.2.5"))
		w.fleet.Want(api.Desired{Release: rel, Update: w.update("v1.2.5", goodProgram+"v1.2.5", 1)})
		w.until("a refusal", 10*time.Minute, func() bool {
			return w.fleet.Status().UpdateError == "update v1.2.5 is refused: version v1.2.5 is below the minimum version v1.3.0, which this machine keeps for htc-zygote (signed in a release that ran here)"
		})
		if !w.runs("ep", "1") {
			t.Error("what ran stopped")
		}
	})
}

// A package below the signed minimum of htc-zygote is not installed.
func TestPackageBelowTheSignedMinimum(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		f := &fakeManager{}
		w.linuxProgram("v1.2.0", api.SelfUpdatePackage, release.RPM, f)
		rel := w.signed(zygoteMinimum("1", "v1.3.0"))
		runningVersion(w, api.Desired{Release: rel})
		d := w.linuxUpdate("v1.2.5", 0, release.RPM, true)
		d.Release = rel
		w.fleet.Want(d)
		w.until("a refusal", 10*time.Minute, func() bool {
			return strings.Contains(w.fleet.Status().UpdateError, "update v1.2.5 is refused: version v1.2.5 is below the minimum version v1.3.0, which this machine keeps for htc-zygote (signed in a release that ran here)")
		})
		if got := f.installs(); len(got) != 0 {
			t.Errorf("installed %q", got)
		}
	})
}

// dropMinimums stops the machine and starts it again without the minimums,
// as after a version of this program from before them wrote the state.
func dropMinimums(w *world) {
	w.t.Helper()
	w.kill()
	st, err := openStore(w.cfg.stateDir)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := st.update(func(s *State) { s.Minimums = Minimums{} }); err != nil {
		w.t.Fatal(err)
	}
	w.start(0)
}

// The minimums of the release that ran well come back after they were
// dropped, without another trial.
func TestMinimumsFromGood(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		r := zygoteMinimum("v1.3.0", "v1.4.0")
		r.MinimumVersion = "v1.2.0"
		runningVersion(w, api.Desired{Release: w.signed(r)})
		want := Minimums{Signed: map[string]string{"sample": "v1.2.0"}, SignedUpdate: "v1.4.0"}
		if m := w.agent.store.get().Minimums; hash(m) != hash(want) {
			t.Fatalf("%+v", m)
		}
		dropMinimums(w)
		w.until("the minimums again", 10*time.Minute, func() bool { return hash(w.agent.store.get().Minimums) == hash(want) })
		if w.agent.store.get().Trial != nil || !w.runs("ep", "v1.3.0") {
			t.Error("another trial")
		}
	})
}

// A release on trial that fails raises no minimum.
func TestFailedTrialRaisesNoMinimum(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		r := zygoteMinimum("v1.3.0", "v1.4.0")
		r.MinimumVersion = "v1.3.0"
		w.docker.dies[image("ep-v1.3.0")] = time.Second
		w.want(r)
		w.until("the rollback", time.Hour, func() bool { st := w.fleet.Status(); return w.runs("ep", "1") && st.RolledBack })
		if m := w.agent.store.get().Minimums; len(m.Signed) != 0 || m.SignedUpdate != "" {
			t.Errorf("%+v", m)
		}
	})
}

// The service's minimum of htc-zygote is kept without a release that ran
// well, or where that release is refused; one that cannot be ordered with
// the version that runs keeps nothing.
func TestFleetMinimumWithoutGood(t *testing.T) {
	off := func(context.Context) string { return api.SelfUpdateOff }
	t.Run("none ran", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.program = &Program{Version: "v1.0.0", Mode: off}
			other, err := release.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			g := w.fleet.Want(api.Desired{Release: signedBy(t, sample("v1.2.0"), other), MinimumVersion: "v1.5.0"})
			w.start(0)
			w.until("a refusal", 10*time.Minute, w.refusedWith(g, "trusted"))
			w.until("the minimum", 10*time.Minute, func() bool { return w.agent.store.get().Minimums.Update == "v1.0.0" })
			if m := w.agent.store.get().Minimums; len(m.Fleet) != 0 {
				t.Errorf("%+v", m)
			}
		})
	})
	t.Run("dev", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.program = &Program{Version: "dev", Mode: off}
			runningVersion(w, api.Desired{Release: w.signed(sample("v1.2.0")), MinimumVersion: "v1.5.0"})
			w.until("the minimum", 10*time.Minute, func() bool { return w.agent.store.get().Minimums.Fleet["sample"] == "v1.2.0" })
			if m := w.agent.store.get().Minimums; m.Update != "" {
				t.Errorf("%+v", m)
			}
		})
	})
	t.Run("refused", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.program = &Program{Version: "v1.0.0", Mode: off}
			rel := w.signed(sample("v1.2.0"))
			runningVersion(w, api.Desired{Release: rel})
			w.kill()
			st, err := openStore(w.cfg.stateDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.update(func(s *State) { s.Minimums = s.Minimums.signed("sample", "v9.0.0") }); err != nil {
				t.Fatal(err)
			}
			g := w.fleet.Want(api.Desired{Release: rel, MinimumVersion: "v1.5.0"})
			w.start(0)
			w.until("a refusal", 10*time.Minute, w.refusedWith(g, "below the minimum version v9.0.0"))
			w.until("the minimum", 10*time.Minute, func() bool { return w.agent.store.get().Minimums.Update == "v1.0.0" })
			if m := w.agent.store.get().Minimums; len(m.Fleet) != 0 {
				t.Errorf("%+v", m)
			}
		})
	})
}
