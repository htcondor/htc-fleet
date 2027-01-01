package setup

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/internal/agent"
	"github.com/htcondor/htc-fleet/internal/fleetd/pkgrepo"
	"github.com/htcondor/htc-fleet/release"
)

func TestUpgradeCommands(t *testing.T) {
	deb := upgradeCommands(release.Deb, "1.2.3-0.rc.4", true)
	want := [][]string{
		{"/usr/bin/apt-get", "update", "-o", "Dir::Etc::SourceList=/etc/apt/sources.list.d/htc-fleet.sources", "-o", "Dir::Etc::SourceParts=-",
			"-o", "APT::Get::List-Cleanup=0", "-o", "APT::Update::Error-Mode=any", "-o", "DPkg::Lock::Timeout=300"},
		{"/usr/bin/apt-get", "install", "--yes", "--no-install-recommends", "--no-remove", "-o", "APT::Get::allow-downgrades=true",
			"-o", "DPkg::Lock::Timeout=300", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold",
			"htc-zygote=1.2.3-0.rc.4"},
	}
	if !slices.EqualFunc(deb, want, slices.Equal) {
		t.Errorf("apt:\n%q\nwant\n%q", deb, want)
	}
	if got := upgradeCommands(release.Deb, "1.2.3-0.rc.4", false); !slices.Contains(got[1], "APT::Get::allow-downgrades=false") {
		t.Errorf("apt without downgrades: %q", got[1])
	}
	if got := upgradeCommands(release.RPM, "1.2.3-1", false); got[0][5] != "install" {
		t.Errorf("dnf: %q", got[0])
	}
	rpm := upgradeCommands(release.RPM, "1.2.3-1", true)
	want = [][]string{{"/usr/bin/dnf", "--assumeyes", "--refresh", "--repo=htc-fleet", "--setopt=install_weak_deps=False", "install", "htc-zygote-1.2.3-1"}}
	if !slices.EqualFunc(rpm, want, slices.Equal) {
		t.Errorf("dnf:\n%q\nwant\n%q", rpm, want)
	}
	if got := upgradeCommands("pkg", "1.2.3-1", true); got != nil {
		t.Errorf("another kind: %q", got)
	}
	// The repository is the one that the service's files name.
	if fleetRepo != pkgrepo.ID || aptSources != "/etc/apt/sources.list.d/"+pkgrepo.SourcesFile {
		t.Errorf("%s, %s", fleetRepo, aptSources)
	}
}

func TestUpgradeArgs(t *testing.T) {
	got := upgradeArgs(release.Deb, "1.2.3-1", "/var/lib/htc-zygote/package/installer.log", "/var/lib/htc-zygote/package/installer.status")
	want := []string{"--quiet", "--collect", "--unit=htc-zygote-upgrade", "--description=Upgrades htc-zygote", "--property=RuntimeMaxSec=960",
		"/usr/sbin/htc-zygote", "upgrade-package", "deb", "1.2.3-1", "/var/lib/htc-zygote/package/installer.log", "/var/lib/htc-zygote/package/installer.status"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

// StartUpgrade takes nothing but a kind of package and a version of the form
// that the packages have.
func TestStartUpgradeRefuses(t *testing.T) {
	for _, c := range [][2]string{
		{release.Deb, "1.2.3-1; rm -rf /"}, {release.Deb, "-1.2.3-1"}, {release.Deb, "1.2.3-1 --force-yes"}, {release.Deb, ""},
		{release.RPM, "1.2.3-$(id)"}, {release.RPM, "1.2.3-1\n"}, {"pkg", "1.2.3-1"}, {"", "1.2.3-1"},
	} {
		if err := StartUpgrade(t.Context(), c[0], c[1], "log", "status"); err == nil || strings.Contains(err.Error(), "systemd-run") {
			t.Errorf("%q: %v", c, err)
		}
	}
}

// fakeRunner records the commands and answers with a status for each.
type fakeRunner struct {
	calls  [][]string
	env    []string
	status []int
	block  bool              // the command runs until it is stopped
	output map[string]string // by argv[1], what it prints besides
	// installed is the version of the package that rpm says is installed,
	// if any.
	installed string
}

func (f *fakeRunner) run(ctx context.Context, out io.Writer, env, argv []string) (int, error) {
	if argv[0] == "rpm" {
		if f.installed == "" {
			_, _ = fmt.Fprintln(out, "package htc-zygote is not installed")
			return 1, nil
		}
		_, _ = fmt.Fprint(out, f.installed)
		return 0, nil
	}
	f.calls, f.env = append(f.calls, argv), env
	_, _ = fmt.Fprintln(out, "ran", argv[1])
	_, _ = fmt.Fprint(out, f.output[argv[1]])
	if f.block {
		<-ctx.Done()
		return -1, nil
	}
	code := 0
	if len(f.status) > 0 {
		code, f.status = f.status[0], f.status[1:]
	}
	return code, nil
}

func (f *fakeHost) upgradeFiles(t *testing.T) (log, status string) {
	t.Helper()
	dir := t.TempDir()
	return filepath.Join(dir, "installer.log"), filepath.Join(dir, "installer.status")
}

func readUpgrade(t *testing.T, log, status string) (string, string) {
	t.Helper()
	l, err := os.ReadFile(log) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	s, err := os.ReadFile(status) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	return string(l), string(s)
}

// stateHas is a host whose agent's state is state, or none if it is empty,
// with the service's repository.
func stateHas(t *testing.T, state string) *fakeHost {
	t.Helper()
	f := newHost(t, PackagedBinary)
	f.put(aptSources, "Types: deb\n")
	if state != "" {
		f.put(filepath.Join(agent.DefaultPaths().StateDir(), "state.json"), state)
	}
	return f
}

// A version below the minimum version is refused; apt installs an older
// version only at or above it. The minimum is the higher of the two in the
// agent's state. Without a known minimum, apt installs no older version, and
// dnf is not asked to install one older than that installed.
func TestUpgradeDowngradesOnlyToTheMinimum(t *testing.T) {
	const minimum = `{"minimums": {"update": "v1.0.0", "signed_update": "v1.2.3"}}`
	const unknown = "the minimum version is not known, so no older version is installed"
	for _, c := range []struct {
		state, version, installed string
		formats                   []string
		refused                   bool
		apt                       string // allow-downgrades
		log                       string
	}{
		{minimum, "1.2.2-1", "", nil, true, "", "htc-zygote 1.2.2-1 is refused: version v1.2.2 is below the minimum version v1.2.3"},
		{minimum, "1.2.3-0.rc.4", "", nil, true, "", "is below the minimum version v1.2.3"},
		{minimum, "1.2.3-1", "1.3.0-1", nil, false, "true", ""},
		{minimum, "1.2.3-0.5.gabc1234", "", nil, false, "true", ""},
		{minimum, "1.3.0-0.rc.1", "", nil, false, "true", ""},
		{`{}`, "0.0.1-1", "1.0.0-1", nil, false, "true", ""},
		{"", "1.2.3-1", "", nil, false, "false", unknown},
		{`{"minimums": `, "1.2.3-1", "1.2.3-1", nil, false, "false", unknown},
		{"", "1.2.3-1", "1.2.3-0.rc.4.2.gabc1234", nil, false, "false", unknown},
		{"", "1.2.3-1", "1.2.4-1", []string{release.RPM}, true, "", "htc-zygote 1.2.3-1 is refused: it is older than 1.2.4-1, which is installed"},
		{"", "1.2.3-1", "1.2.3-0.1a2b3c4", []string{release.RPM}, true, "", "htc-zygote 1.2.3-1 is refused: it cannot be compared with 1.2.3-0.1a2b3c4"},
		{"", "1.2.3-1", "1.2.4-1", []string{release.Deb}, false, "false", unknown}, // apt refuses it itself
	} {
		formats := c.formats
		if formats == nil {
			formats = []string{release.Deb, release.RPM}
		}
		for _, format := range formats {
			f := stateHas(t, c.state)
			log, status := f.upgradeFiles(t)
			r := &fakeRunner{installed: c.installed}
			err := f.upgradePackage(t.Context(), format, c.version, log, status, r.run)
			gotLog, gotStatus := readUpgrade(t, log, status)
			want := "install"
			if format == release.Deb {
				want = "APT::Get::allow-downgrades=" + c.apt
			}
			switch {
			case c.refused:
				if err == nil || len(r.calls) != 0 || gotStatus != "1\n" || !strings.Contains(gotLog, c.log) {
					t.Errorf("%s %s %s over %s: %v %q %q %q", c.state, format, c.version, c.installed, err, r.calls, gotStatus, gotLog)
				}
			case err != nil || len(r.calls) == 0 || !slices.Contains(r.calls[len(r.calls)-1], want) || !strings.Contains(gotLog, c.log):
				t.Errorf("%s %s %s over %s: %v %q %q", c.state, format, c.version, c.installed, err, r.calls, gotLog)
			}
		}
	}
}

func TestUpgradePackage(t *testing.T) {
	for name, c := range map[string]struct {
		format, version string
		repo            bool // the apt sources are there
		status          []int
		calls           int
		wantStatus      string
		wantLog         string
	}{
		"apt":            {release.Deb, "1.2.3-1", true, nil, 2, "0\n", "ran update\nran install\n"},
		"apt fails":      {release.Deb, "1.2.3-1", true, []int{0, 100}, 2, "100\n", "ran install\n"},
		"update fails":   {release.Deb, "1.2.3-1", true, []int{100}, 1, "100\n", "ran update\n"},
		"no apt sources": {release.Deb, "1.2.3-1", false, nil, 0, "1\n", "the service's repository is not in /etc/apt/sources.list.d/htc-fleet.sources\n"},
		"dnf":            {release.RPM, "1.2.3-1", false, nil, 1, "0\n", "ran --assumeyes\n"},
		"dnf fails":      {release.RPM, "1.2.3-1", false, []int{1}, 1, "1\n", "ran --assumeyes\n"},
		"odd version":    {release.RPM, "1.2.3-1 x", false, nil, 0, "2\n", "is not a version of a package of htc-zygote"},
		"odd kind":       {"tar", "1.2.3-1", false, nil, 0, "2\n", `"tar" is not a kind of package`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHost(t, PackagedBinary)
			if c.repo {
				f.put(aptSources, "Types: deb\n")
			}
			log, status := f.upgradeFiles(t)
			r := &fakeRunner{status: c.status}
			err := f.upgradePackage(t.Context(), c.format, c.version, log, status, r.run)
			gotLog, gotStatus := readUpgrade(t, log, status)
			if len(r.calls) != c.calls || gotStatus != c.wantStatus || !strings.HasSuffix(gotLog, c.wantLog) && !strings.Contains(gotLog, c.wantLog) {
				t.Errorf("calls %q, status %q, log %q, err %v", r.calls, gotStatus, gotLog, err)
			}
			if len(r.calls) > 0 && !slices.Equal(r.env, []string{"DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_SUSPEND=1"}) {
				t.Errorf("env %q", r.env)
			}
		})
	}
}

// A signature of the repository that apt refuses stops the upgrade, and the
// log's last line, which the agent reports, says so.
func TestUpgradeRefusedSignature(t *testing.T) {
	for _, c := range []struct {
		status int
		output string
	}{
		{0, "W: GPG error: https://fleet.example.org/repo/deb ./ InRelease: The following signatures couldn't be verified because the public key is not available: NO_PUBKEY 96866E1EE76F9B08\nW: Some index files failed to download. They have been ignored, or old ones used instead.\n"},
		{100, "W: OpenPGP signature verification failed: https://fleet.example.org/repo/deb ./ InRelease: Sub-process /usr/bin/sqv returned an error code (1), error message is: Missing key 68B5441D140A8EC97872993396866E1EE76F9B08, which is needed to verify signature.\nE: Some index files failed to download. They have been ignored, or old ones used instead.\n"},
		{100, "E: The repository 'https://fleet.example.org/repo/deb ./ InRelease' is not signed.\n"},
	} {
		f := newHost(t, PackagedBinary)
		f.put(aptSources, "Types: deb\n")
		log, status := f.upgradeFiles(t)
		r := &fakeRunner{status: []int{c.status}, output: map[string]string{"update": c.output}}
		err := f.upgradePackage(t.Context(), release.Deb, "1.2.3-1", log, status, r.run)
		gotLog, gotStatus := readUpgrade(t, log, status)
		lines := strings.Split(strings.TrimSpace(gotLog), "\n")
		if len(r.calls) != 1 || gotStatus != "100\n" || err == nil ||
			!strings.HasPrefix(lines[len(lines)-1], "apt refused the signature of the service's repository with the keys that /etc/apt/sources.list.d/htc-fleet.sources trusts: ") {
			t.Errorf("calls %q, status %q, log %q, err %v", r.calls, gotStatus, gotLog, err)
		}
	}
}

// A package manager that does not finish in time is stopped, and the status
// says so.
func TestUpgradePackageTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newHost(t, PackagedBinary)
		f.put(aptSources, "Types: deb\n")
		log, status := f.upgradeFiles(t)
		start := time.Now()
		r := &fakeRunner{block: true}
		if err := f.upgradePackage(t.Context(), release.Deb, "1.2.3-1", log, status, r.run); err == nil {
			t.Error("no error")
		}
		gotLog, gotStatus := readUpgrade(t, log, status)
		if gotStatus != "124\n" || !strings.Contains(gotLog, "apt-get took more than 15m0s") || len(r.calls) != 1 || time.Since(start) != UpgradeLimit {
			t.Errorf("status %q, log %q, calls %d, after %s", gotStatus, gotLog, len(r.calls), time.Since(start))
		}
	})
}

func TestPackageFormat(t *testing.T) {
	for name, c := range map[string]struct {
		self, owner string
		systemd     bool
		managers    []string
		want        string
	}{
		"deb":              {PackagedBinary, release.Deb, true, []string{aptGet}, release.Deb},
		"rpm":              {PackagedBinary, release.RPM, true, []string{dnf}, release.RPM},
		"rpm without dnf":  {PackagedBinary, release.RPM, true, []string{aptGet}, ""},
		"deb without apt":  {PackagedBinary, release.Deb, true, []string{dnf}, ""},
		"no systemd":       {PackagedBinary, release.Deb, false, []string{aptGet}, ""},
		"not a package's":  {PackagedBinary, "", true, []string{aptGet, dnf}, ""},
		"installer's":      {localBinary, release.Deb, true, []string{aptGet}, ""},
		"elsewhere, owned": {"/opt/htc-zygote", release.Deb, true, []string{aptGet}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHost(t, c.self)
			f.format = func(_ context.Context, path string) string {
				if path == c.self {
					return c.owner
				}
				return ""
			}
			if c.systemd {
				f.put("/run/systemd/system/.keep", "")
			}
			for _, m := range c.managers {
				f.put(m, "program")
			}
			if got := f.packageFormat(t.Context()); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
