package main

import (
	"bytes"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/release"
)

// do runs htc-release and returns what it printed.
func do(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	stdout = &out
	t.Cleanup(func() { stdout = os.Stdout })
	err := run(args)
	return out.String(), err
}

func must(t *testing.T, args ...string) string {
	t.Helper()
	out, err := do(t, args...)
	if err != nil {
		t.Fatalf("%s: %v", strings.Join(args, " "), err)
	}
	return out
}

func write(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// releaseDir writes a release of the name.
func releaseDir(t *testing.T, dir, name string) string {
	t.Helper()
	r := release.Release{Format: release.Format, Name: name, Version: "1", Components: []release.Component{{
		Name: "app", Image: "example.org/app@sha256:" + strings.Repeat("a", 64), Network: "none"}}}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	d := filepath.Join(dir, name)
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(d, "release.json"), string(data))
	return d
}

func TestEndorseAndSign(t *testing.T) {
	dir := t.TempDir()
	root, fleet := filepath.Join(dir, "root"), filepath.Join(dir, "fleet")
	must(t, "keygen", root)
	must(t, "keygen", fleet)

	endorsement := write(t, filepath.Join(dir, "endorsement.json"),
		must(t, "endorse", "-key", root, "-names", "example-*, other", "-fleets", "https://fleet.example.org", "-days", "30", "-note", "Example", fleet+".pub"))
	shown := must(t, "verify-endorsement", "-pub", root+".pub", endorsement)
	for _, want := range []string{`"example-*"`, `"other"`, `"https://fleet.example.org"`, `"Example"`, `"key_id"`} {
		if !strings.Contains(shown, want) {
			t.Errorf("the endorsement lacks %s:\n%s", want, shown)
		}
	}
	if _, err := do(t, "verify-endorsement", "-pub", fleet+".pub", endorsement); err == nil {
		t.Error("an endorsement verified with the key it endorses")
	}

	signed := write(t, filepath.Join(dir, "signed.json"), must(t, "sign", "-key", fleet, releaseDir(t, dir, "example-spark")))
	if _, err := do(t, "verify", "-pub", root+".pub", signed); err == nil {
		t.Error("verified without the endorsement")
	}
	must(t, "verify", "-pub", root+".pub", "-endorsement", endorsement, "-fleet", "https://fleet.example.org/", signed)
	if _, err := do(t, "verify", "-pub", root+".pub", "-endorsement", endorsement, "-fleet", "https://another.example.org", signed); err == nil ||
		!strings.Contains(err.Error(), "other fleets") {
		t.Errorf("another fleet: %v", err)
	}
	outside := write(t, filepath.Join(dir, "outside.json"), must(t, "sign", "-key", fleet, releaseDir(t, dir, "upstream")))
	if _, err := do(t, "verify", "-pub", root+".pub", "-endorsement", endorsement, outside); err == nil ||
		!strings.Contains(err.Error(), "may sign only releases named example-*, other") {
		t.Errorf("a name outside the endorsement: %v", err)
	}

	revocation := write(t, filepath.Join(dir, "revocation.json"), must(t, "revoke", "-key", root, fleet+".pub"))
	if _, err := do(t, "verify", "-pub", root+".pub", "-endorsement", endorsement, "-endorsement", revocation, signed); err == nil ||
		!strings.Contains(err.Error(), "withdrawn") {
		t.Errorf("revoked: %v", err)
	}

	for name, args := range map[string][]string{
		"no names":       {"endorse", "-key", root, "-all-fleets", fleet + ".pub"},
		"every name":     {"endorse", "-key", root, "-names", "*", "-all-fleets", fleet + ".pub"},
		"too long":       {"endorse", "-key", root, "-names", "a", "-days", "2000", "-all-fleets", fleet + ".pub"},
		"revoke a name":  {"revoke", "-key", root, "-names", "a", fleet + ".pub"},
		"revoke fleets":  {"revoke", "-key", root, "-all-fleets", fleet + ".pub"},
		"not a key file": {"endorse", "-key", root, "-names", "a", "-all-fleets", endorsement},
		"no fleets":      {"endorse", "-key", root, "-names", "a", fleet + ".pub"},
		"both":           {"endorse", "-key", root, "-names", "a", "-fleets", "https://fleet.example.org", "-all-fleets", fleet + ".pub"},
	} {
		if _, err := do(t, args...); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// For every service, if that is what is asked.
	all := write(t, filepath.Join(dir, "all.json"), must(t, "endorse", "-key", root, "-names", "example-*", "-all-fleets", fleet+".pub"))
	must(t, "verify", "-pub", root+".pub", "-endorsement", all, "-fleet", "https://another.example.org", signed)
}

// The Mac package of the version is listed beside the Linux packages; others
// are left out.
func TestPackageSums(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"htc-zygote_1.2.3-1_amd64.deb", "htc-zygote-1.2.3-1.x86_64.rpm", "htc-mac-v1.2.3.pkg",
		"htc-mac-v1.2.2.pkg", "htc-mac-v1.2.3-arm64-unsigned.pkg", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sums, err := packageSums(dir, "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 3 || sums["htc-mac-v1.2.3.pkg"] == "" {
		t.Errorf("got %v", sums)
	}

	// The Mac package alone is not enough.
	mac := t.TempDir()
	if err := os.WriteFile(filepath.Join(mac, "htc-mac-v1.2.3.pkg"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := packageSums(mac, "v1.2.3"); err == nil || !strings.Contains(err.Error(), "no package of htc-zygote") {
		t.Errorf("got %v", err)
	}
}

// A release's min_zygote is checked against what the release uses, and
// signed beside the release.
func TestMinZygote(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	must(t, "keygen", key)
	d := filepath.Join(dir, "r")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(d, "p.apparmor"), "profile p {\n  file,\n  userns,\n}\n")
	declare := func(minZygote string) {
		write(t, filepath.Join(d, "release.json"), `{"format": 1, "name": "r", "version": "1", "epoch": 0, "min_zygote": "`+minZygote+`",
			"components": [{"name": "app", "image": "example.org/app@sha256:`+strings.Repeat("a", 64)+`", "network": "none", "apparmor": "@p.apparmor"}]}`)
	}
	declare("v0.1.0-rc.18")
	for _, command := range [][]string{{"check", d}, {"sign", "-key", key, d}} {
		if _, err := do(t, command...); err == nil || !strings.Contains(err.Error(), "older than v0.1.0-rc.19, which the userns rule") {
			t.Errorf("%s: %v", command[0], err)
		}
	}
	declare("v0.1.0-rc.19")
	must(t, "check", d)
	signed := write(t, filepath.Join(dir, "signed.json"), must(t, "sign", "-key", key, d))
	var f release.SignedFile
	data, err := os.ReadFile(signed) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &f); err != nil || f.Requirements == nil {
		t.Fatalf("%v: %s", err, data)
	}
	shown := must(t, "verify", "-pub", key+".pub", signed)
	if !strings.Contains(shown, `"min_zygote": "v0.1.0-rc.19"`) {
		t.Errorf("verify:\n%s", shown)
	}
	// The requirements of another release are refused.
	g := f
	other, err := release.SignFile(&release.Release{Format: release.Format, Name: "r", Version: "2", Components: []release.Component{{
		Name: "app", Image: "example.org/app@sha256:" + strings.Repeat("b", 64), Network: "none"}}}, "v0.1.0-rc.7", readTestKey(t, key))
	if err != nil {
		t.Fatal(err)
	}
	g.Requirements = other.Requirements
	moved, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := do(t, "verify", "-pub", key+".pub", write(t, filepath.Join(dir, "moved.json"), string(moved))); err == nil ||
		!strings.Contains(err.Error(), "another release") {
		t.Errorf("the requirements of another release: %v", err)
	}
	// Without one, there is nothing beside the release.
	write(t, filepath.Join(d, "release.json"), `{"format": 1, "name": "r", "version": "1", "epoch": 0,
		"components": [{"name": "app", "image": "example.org/app@sha256:`+strings.Repeat("a", 64)+`", "network": "none"}]}`)
	if out := must(t, "sign", "-key", key, d); strings.Contains(out, "requirements") {
		t.Errorf("requirements without a minimum:\n%s", out)
	}
}

func readTestKey(t *testing.T, path string) *mldsa.PrivateKey {
	t.Helper()
	key, err := readKey(path)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// Each release made from spark/release declares the oldest htc-zygote that
// runs it, no older than what it uses needs.
func TestSparkReleasesDeclareTheirMinimum(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("the releases are made by a script, which needs Python")
	}
	for _, flags := range [][]string{{}, {"--vpn"}, {"--wsl"}, {"--wsl", "--vpn"}, {"--mac"}} {
		out := filepath.Join(t.TempDir(), "r")
		args := append([]string{"../../spark/tools/release", "--version", "1.0", "--epoch", "0"}, flags...)
		if !slices.Contains(flags, "--mac") {
			args = append(args, "--image", "ghcr.io/example/htc-ep@sha256:"+strings.Repeat("0", 64))
		}
		cmd := exec.CommandContext(t.Context(), python, append(args, out)...) //nolint:gosec // the test's own arguments
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tools/release %v: %v\n%s", flags, err, msg)
		}
		r, minZygote, err := load(out)
		if err != nil {
			t.Fatal(err)
		}
		need, why := r.ZygoteNeeded()
		if minZygote == "" && need != "" {
			t.Errorf("%s declares no min_zygote; it needs %s for %s", r.Name, need, why)
		}
		if err := errors.Join(r.Validate(), release.CheckMinZygote(r, minZygote)); err != nil {
			t.Errorf("%s: %v", r.Name, err)
		}
	}
}
