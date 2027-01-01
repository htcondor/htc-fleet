package release

import (
	"bytes"
	"crypto/mldsa"
	"slices"
	"strings"
	"testing"
)

// The order agrees with packaging/version.sh, which makes v1.2.3-rc1 the
// package 1.2.3-0.rc1: a release candidate comes before its final version.
func TestBelowMinimum(t *testing.T) {
	for _, c := range []struct {
		version, minimum string
		below            bool
	}{
		{"v1.2.3", "", false},
		{"dev", "", false},
		{"v1.2.3", "v1.2.3", false},
		{"v1.2.4", "v1.2.3", false},
		{"v1.2.3", "v1.2.4", true},
		{"v1.2.3-rc.1", "v1.2.3", true},
		{"v1.2.3", "v1.2.3-rc.9", false},
		{"v1.2.3-rc1", "v1.2.3-rc.1", false},
		{"v1.2.3-rc.2", "v1.2.3-rc.10", true},
		{"v1.2.3-rc.10", "v1.2.3-rc.2", false},
		{"v1.10.0", "v1.9.9", false},
		{"v2.0.0-rc.1", "v1.99.99", false},
		// A build after a tag comes just after it, and before the next.
		{"v0.1.1-rc.17-41-g09b7a3b6", "v0.1.1-rc.17", false},
		{"v0.1.1-rc.17-41-g09b7a3b6-dirty", "v0.1.1-rc.17", false},
		{"v0.1.1-rc.17-41-g09b7a3b6", "v0.1.1-rc.16", false},
		{"v0.1.1-rc.17-41-g09b7a3b6", "v0.1.1-rc.18", true},
		{"v0.1.1-rc.17-41-g09b7a3b6", "v0.1.1", true},
		{"v1.2.3-4-gabcdef0", "v1.2.3", false},
		{"v1.2.3-4-gabcdef0", "v1.2.4-rc.1", true},
	} {
		why := BelowMinimum(c.version, c.minimum)
		if (why != "") != c.below {
			t.Errorf("%s with minimum %q: %q", c.version, c.minimum, why)
		}
	}
	// What cannot be ordered is not accepted where there is a minimum.
	for _, v := range []string{"dev", "abc1234", "1.2.3", "", "v1.2-4-gabcdef0", "v1.2.3-4-g", "v1.2.3-rc.17-dirty"} {
		if why := BelowMinimum(v, "v0.0.1"); !strings.Contains(why, "cannot be compared") {
			t.Errorf("%q: %q", v, why)
		}
	}
	if why := BelowMinimum("v1.2.3-rc.1", "v1.2.3"); why != "version v1.2.3-rc.1 is below the minimum version v1.2.3" {
		t.Errorf("%q", why)
	}
}

func TestCappedAndHigherMinimum(t *testing.T) {
	for _, c := range []struct{ minimum, running, want string }{
		{"v1.2.0", "v1.3.0", "v1.2.0"},
		{"v1.4.0", "v1.3.0", "v1.3.0"},
		{"v1.3.0", "v1.3.0-rc.2", "v1.3.0-rc.2"},
		{"v1.3.0", "dev", ""},
		{"v1.3.0", "v1.2.0-5-gabcdef0", "v1.2.0"},
		{"v1.3.0", "v1.3.0-5-gabcdef0", "v1.3.0"},
		{"", "v1.3.0", ""},
	} {
		if got := CappedMinimum(c.minimum, c.running); got != c.want {
			t.Errorf("CappedMinimum(%q, %q) = %q, want %q", c.minimum, c.running, got, c.want)
		}
	}
	if HigherMinimum("v1.2.0", "v1.10.0") != "v1.10.0" || HigherMinimum("v1.2.0", "") != "v1.2.0" || HigherMinimum("", "v1.0.0-rc.3") != "v1.0.0-rc.3" ||
		HigherMinimum("v1.0.0", "v1.0.0-rc.3") != "v1.0.0" {
		t.Error("HigherMinimum")
	}
	for _, v := range []string{"", "v1.2.3", "v1.2.3-rc.4", "v1.2.3-rc4"} {
		if err := CheckMinimumVersion(v); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
	for _, v := range []string{"1.2.3", "v1.2", "v1.2.3-4-gabcdef0", "latest", " v1.2.3"} {
		if CheckMinimumVersion(v) == nil {
			t.Errorf("%q is taken", v)
		}
	}
}

// A release with a minimum version needs a version of the same shape at or
// above it, and the feature; one without has neither, and its payload is as
// it was.
func TestReleaseMinimumVersion(t *testing.T) {
	r := sample()
	r.Version = "v1.2.3"
	if slices.Contains(r.Needs(), FeatureMinimum) {
		t.Error("a release without a minimum needs the feature")
	}
	_, key := newKey(t)
	e, err := Sign(r, key)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(e.Payload, []byte("minimum")) {
		t.Errorf("the payload names a minimum: %s", e.Payload)
	}
	r.MinimumVersion = "v1.2.0"
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Needs(), FeatureMinimum) || !slices.Contains(Features, FeatureMinimum) {
		t.Error("the feature")
	}
	if e, err = Sign(r, key); err != nil {
		t.Fatal(err)
	}
	got, err := Open(e, []*mldsa.PublicKey{key.PublicKey()})
	if err != nil || got.MinimumVersion != "v1.2.0" {
		t.Fatalf("%v %+v", err, got)
	}
	out, err := got.Render(map[string]string{"host_name": "h"})
	if err != nil || out.MinimumVersion != "v1.2.0" {
		t.Errorf("rendered: %v %q", err, out.MinimumVersion)
	}
	for _, c := range []struct{ version, minimum, want string }{
		{"v1.2.3", "v1.2.4", "below the minimum version"},
		{"v1.2.3-rc.1", "v1.2.3", "below the minimum version"},
		{"1", "v1.2.3", "cannot be compared"},
		{"v1.2.3", "1.2", "minimum_version"},
	} {
		r.Version, r.MinimumVersion = c.version, c.minimum
		if err := r.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s with minimum %s: %v", c.version, c.minimum, err)
		}
	}
}

func TestPackageBelowMinimum(t *testing.T) {
	for _, c := range []struct {
		pkg, minimum string
		below        bool
	}{
		{"1.2.3-1", "", false},
		{"1.2.3-1", "v1.2.3", false},
		{"1.2.3-0.rc.4", "v1.2.3", true},
		{"1.2.3-0.rc.4", "v1.2.3-rc.4", false},
		{"1.2.3-0.rc4", "v1.2.3-rc.5", true},
		{"1.2.2-1", "v1.2.3-rc.1", true},
		{"1.2.4-1", "v1.2.3", false},
		{"0.0.0-0.abc1234", "v0.0.1", true},
		{"1.2.3-2", "v1.0.0", true}, // not of a release: cannot be compared
		{"0.1.1-0.rc.17.41.g09b7a3b6", "v0.1.1-rc.17", false},
		{"0.1.1-0.rc.17.41.g09b7a3b6", "v0.1.1-rc.18", true},
		{"1.2.3-0.5.gabc1234.dirty", "v1.2.3", false},
		{"1.2.3-0.5.gabc1234", "v1.2.4", true},
	} {
		if got := PackageBelowMinimum(c.pkg, c.minimum) != ""; got != c.below {
			t.Errorf("%s with minimum %q: %v", c.pkg, c.minimum, got)
		}
	}
	// A package is ordered as the version that it was made from.
	for _, tag := range []string{"v1.2.3", "v1.2.3-rc.4", "v1.2.3-rc4", "v1.2.2", "v1.3.0-beta.1",
		"v1.2.3-5-gabc1234", "v1.2.3-5-gabc1234-dirty", "v1.2.3-rc.4-5-gabc1234", "v1.2.3-rc.3-12-g0123456789ab", "abc1234"} {
		for _, minimum := range []string{"v1.2.3", "v1.2.3-rc.4", "v1.2.3-rc.5"} {
			if (PackageBelowMinimum(PackageVersion(tag), minimum) == "") != (BelowMinimum(tag, minimum) == "") {
				t.Errorf("%s (%s) with minimum %s", tag, PackageVersion(tag), minimum)
			}
		}
	}
}

// A release may carry a minimum version of htc-zygote, which alone needs the
// feature. A release without it signs the same bytes as before it.
func TestReleaseZygoteMinimumVersion(t *testing.T) {
	r := &Release{Format: 1, Name: "n", Version: "v1.0.0", Epoch: 2, Components: []Component{{Name: "c", Image: "example.org/c@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Network: "none"}}}
	_, key := newKey(t)
	e, err := Sign(r, key)
	if err != nil {
		t.Fatal(err)
	}
	const was = `{"format":1,"name":"n","version":"v1.0.0","epoch":2,"components":[{"name":"c","image":"example.org/c@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","network":"none"}]}`
	if string(e.Payload) != was {
		t.Errorf("payload\n got %s\nwant %s", e.Payload, was)
	}

	r = sample()
	r.ZygoteMinimumVersion = "v1.3.0"
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Needs(), FeatureMinimum) {
		t.Error("a release with a minimum version of htc-zygote does not need the feature")
	}
	if e, err = Sign(r, key); err != nil {
		t.Fatal(err)
	}
	got, err := Open(e, []*mldsa.PublicKey{key.PublicKey()})
	if err != nil || got.ZygoteMinimumVersion != "v1.3.0" {
		t.Fatalf("%v %+v", err, got)
	}
	out, err := got.Render(map[string]string{"host_name": "h"})
	if err != nil || out.ZygoteMinimumVersion != "v1.3.0" {
		t.Errorf("rendered: %v %q", err, out.ZygoteMinimumVersion)
	}
	r.ZygoteMinimumVersion = "1.3"
	if err := r.Validate(); err == nil || !strings.Contains(err.Error(), "zygote_minimum_version") {
		t.Errorf("a bad minimum version of htc-zygote: %v", err)
	}
	// It may not be below the first htc-zygote that keeps it.
	r.ZygoteMinimumVersion = "v0.1.1-rc.17"
	if err := r.Validate(); err == nil || !strings.Contains(err.Error(), "zygote_minimum_version v0.1.1-rc.17 is below v0.1.1-rc.18, the first htc-zygote that keeps minimum versions") {
		t.Errorf("below the first: %v", err)
	}
	r.ZygoteMinimumVersion = "v0.1.1-rc.18"
	if err := r.Validate(); err != nil {
		t.Errorf("the first: %v", err)
	}
}

// Packages are ordered as the versions they were made from.
func TestComparePackageVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.2.3-1", "1.2.3-1", 0},
		{"1.2.3-1", "1.2.4-1", -1},
		{"1.2.3-0.rc.4", "1.2.3-1", -1},
		{"1.2.3-0.rc.10", "1.2.3-0.rc.9", 1},
		{"0.1.1-0.rc.17.41.g09b7a3b6", "0.1.1-0.rc.17", 1},
		{"0.1.1-0.rc.17.41.g09b7a3b6", "0.1.1-0.rc.18", -1},
		{"0.1.1-0.rc.17.41.g09b7a3b6", "0.1.1-0.rc.17.42.gabcdef0", -1},
		{"1.2.3-0.5.gabc1234.dirty", "1.2.3-1", 1},
	} {
		if got, ok := ComparePackageVersions(c.a, c.b); !ok || got != c.want {
			t.Errorf("%s, %s: %d %v", c.a, c.b, got, ok)
		}
	}
	for _, c := range [][2]string{{"0.0.0-0.1a2b3c4", "1.2.3-1"}, {"1.2.3-1", "1.2.3-2"}, {"1.2.3-1", ""}} {
		if _, ok := ComparePackageVersions(c[0], c[1]); ok {
			t.Errorf("%q, %q ordered", c[0], c[1])
		}
	}
}
