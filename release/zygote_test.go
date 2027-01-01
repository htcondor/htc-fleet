package release

import (
	"bytes"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestCompareZygoteVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"v0.1.0-rc.18", "v0.1.0-rc.19", -1},
		{"v0.1.0-rc.2", "v0.1.0-rc.10", -1}, // by number, not as text
		{"v0.1.0-rc.19", "v0.1.0", -1},      // a prerelease before its final version
		{"v0.1.0", "v0.1.1-rc.1", -1},
		{"v0.1.0", "v0.1.0", 0},
		{"v0.1.0-rc.4", "v0.1.0-rc4", 0},
		{"v0.2.0", "v0.10.0", -1},
		{"v1.0.0", "v0.99.99", 1},
		{"v0.1.0-beta.3", "v0.1.0-rc.1", -1},
		{"v0.1.0-rc", "v0.1.0-rc.1", -1},
	} {
		got, ok := CompareZygoteVersions(c.a, c.b)
		if !ok || got != c.want {
			t.Errorf("%s vs %s: %d %v, want %d", c.a, c.b, got, ok, c.want)
		}
		if back, _ := CompareZygoteVersions(c.b, c.a); back != -c.want {
			t.Errorf("%s vs %s: %d the other way", c.b, c.a, back)
		}
	}
	// Unknown versions are not older than anything, nor is anything older
	// than them.
	for _, v := range []string{"", "dev", "abc1234", "v0.1.0-12-gabcdef0", "0.1.0", "v0.1"} {
		if _, ok := CompareZygoteVersions(v, "v0.1.0"); ok {
			t.Errorf("%q compares", v)
		}
		if ZygoteOlder(v, "v9.0.0") || ZygoteOlder("v0.0.1", v) {
			t.Errorf("%q is taken to be older, or newer", v)
		}
	}
	if !ZygoteOlder("v0.1.0-rc.18", "v0.1.0-rc.19") || ZygoteOlder("v0.1.0-rc.19", "v0.1.0-rc.19") || ZygoteOlder("v0.1.0", "v0.1.0-rc.19") {
		t.Error("ZygoteOlder")
	}
	if LaterZygote("v0.1.0-rc.19", "v0.1.0") != "v0.1.0" || LaterZygote("v0.1.0", "") != "v0.1.0" || LaterZygote("", "v0.1.0-rc.7") != "v0.1.0-rc.7" ||
		LaterZygote("dev", "v0.1.0") != "v0.1.0" {
		t.Error("LaterZygote")
	}
}

// What a release uses tells the oldest htc-zygote that runs it.
func TestZygoteNeeded(t *testing.T) {
	r := sample()
	if v, why := r.ZygoteNeeded(); v != "" || why != "" {
		t.Errorf("plain release: %q %q", v, why)
	}
	r.Components[1].AppArmor = "profile p {\n  file,\n  # userns,\n  userns,\n}\n"
	if v, why := r.ZygoteNeeded(); v != "v0.1.0-rc.19" || !strings.Contains(why, "userns rule") || !strings.Contains(why, "component ep") {
		t.Errorf("userns: %q %q", v, why)
	}
	r.Components[1].DockerJobs = &DockerJobs{Images: []string{"example.org/"}, Networks: []string{"none"}}
	if v, _ := r.ZygoteNeeded(); v != "v0.1.0" {
		t.Errorf("docker jobs: %q", v)
	}
	r = sample()
	r.Host = HostWSL
	if v, _ := r.ZygoteNeeded(); v != "v0.1.0-rc.14" {
		t.Errorf("host: %q", v)
	}
	for _, r := range []*Release{{MinimumVersion: "v1.0.0"}, {ZygoteMinimumVersion: "v1.0.0"}} {
		if v, why := r.ZygoteNeeded(); v != "v0.1.1-rc.18" || why != "a minimum version" {
			t.Errorf("minimum: %q %q", v, why)
		}
	}
	for _, text := range []string{"userns,", "  userns create,\n", "network,\n\tuserns,\n"} {
		if !HasUsernsRule(text) {
			t.Errorf("%q has the rule", text)
		}
	}
	for _, text := range []string{"", "# userns,", "usernsx,", "deny userns", "@{userns}=1"} {
		if HasUsernsRule(text) {
			t.Errorf("%q does not have the rule", text)
		}
	}
}

// A minimum below what the release uses needs is refused, so that the one
// who signs cannot forget what the release needs.
func TestCheckMinZygote(t *testing.T) {
	r := sample()
	r.Components[1].AppArmor = "profile p {\n  userns,\n}\n"
	for _, ok := range []string{"", "v0.1.0-rc.19", "v0.1.0", "v0.2.0-rc.1"} {
		if err := CheckMinZygote(r, ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	err := CheckMinZygote(r, "v0.1.0-rc.18")
	if err == nil || !strings.Contains(err.Error(), "older than v0.1.0-rc.19, which the userns rule of the AppArmor profile of component ep needs") {
		t.Errorf("rc.18: %v", err)
	}
	if err := CheckMinZygote(r, "0.1.0"); err == nil {
		t.Error("a minimum of the wrong shape")
	}
	_, key := newKey(t)
	if _, err := SignFile(r, "v0.1.0-rc.18", key); err == nil {
		t.Error("SignFile signed a minimum that is too old")
	}
}

func TestRequirements(t *testing.T) {
	pub, key := newKey(t)
	otherPub, otherKey := newKey(t)
	f, err := SignFile(sample(), "v0.1.0-rc.19", key)
	if err != nil {
		t.Fatal(err)
	}
	q, err := OpenRequirements(f, pub)
	if err != nil || q.MinZygote != "v0.1.0-rc.19" || q.Release != f.Digest() {
		t.Fatalf("OpenRequirements: %+v %v", q, err)
	}
	// Through a file, as the repository holds it.
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	var read SignedFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&read); err != nil {
		t.Fatal(err)
	}
	if q, err := Keys([]*mldsa.PublicKey{otherPub, pub}).Requirements(&read); err != nil || q.MinZygote != "v0.1.0-rc.19" {
		t.Fatalf("Trust.Requirements: %+v %v", q, err)
	}

	// Hosts are sent the envelope alone, and read it as hosts of earlier
	// versions do: it has nothing that they do not know.
	if !bytes.Contains(data, []byte(`"requirements"`)) || bytes.Contains(f.Payload, []byte("zygote")) {
		t.Errorf("the minimum is in the release: %s", f.Payload)
	}
	if r, err := Open(&read.Envelope, []*mldsa.PublicKey{pub}); err != nil || r.Name != "test" {
		t.Errorf("Open: %v", err)
	}

	refused := func(what string, g *SignedFile, pub *mldsa.PublicKey) {
		t.Helper()
		if q, err := OpenRequirements(g, pub); err == nil {
			t.Errorf("%s: %+v", what, q)
		}
	}
	// A changed minimum.
	changed := *f.Requirements
	changed.Payload = bytes.Replace(changed.Payload, []byte("rc.19"), []byte("rc.10"), 1)
	refused("changed minimum", &SignedFile{Envelope: f.Envelope, Requirements: &changed}, pub)
	// The requirements of another release.
	g, err := SignFile(jobsSample(), "v0.1.0", key)
	if err != nil {
		t.Fatal(err)
	}
	refused("another release's", &SignedFile{Envelope: f.Envelope, Requirements: g.Requirements}, pub)
	// Signed by another key than the release.
	h, err := SignFile(sample(), "v0.1.0-rc.10", otherKey)
	if err != nil {
		t.Fatal(err)
	}
	refused("another key's", &SignedFile{Envelope: f.Envelope, Requirements: h.Requirements}, pub)
	borrowed := *h.Requirements
	borrowed.KeyID = f.KeyID
	refused("borrowed key id", &SignedFile{Envelope: f.Envelope, Requirements: &borrowed}, pub)
	// A release signature is not a requirements signature.
	release := f.Envelope
	refused("the release as requirements", &SignedFile{Envelope: f.Envelope, Requirements: &release}, pub)
	if _, err := Keys([]*mldsa.PublicKey{otherPub}).Requirements(f); !errors.Is(err, ErrUntrusted) {
		t.Errorf("untrusted key: %v", err)
	}

	// Without a minimum there are none.
	none, err := SignFile(sample(), "", key)
	if err != nil || none.Requirements != nil {
		t.Fatalf("no minimum: %+v %v", none, err)
	}
	if q, err := OpenRequirements(none, pub); q != nil || err != nil {
		t.Errorf("no requirements: %+v %v", q, err)
	}
}

// The requirements of a release signed by an endorsed key are verified with
// that key.
func TestRequirementsOfAnEndorsedKey(t *testing.T) {
	w := newEndorsing(t)
	tr, err := w.trust(during, w.sign(w.endorsement(), w.root))
	if err != nil {
		t.Fatal(err)
	}
	r := sample()
	r.Name = "example-spark"
	f, err := SignFile(r, "v0.1.0-rc.19", w.fleetKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := tr.Check(&f.Envelope); err != nil {
		t.Fatal(err)
	}
	if q, err := tr.Requirements(f); err != nil || q.MinZygote != "v0.1.0-rc.19" {
		t.Errorf("%+v %v", q, err)
	}
}
