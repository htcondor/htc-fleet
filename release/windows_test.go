package release

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var windowsVersions = []struct{ version, want string }{
	{"v0.1.1-rc.17", "0.1.1017"},
	{"v0.1.1-rc.18", "0.1.1018"},
	{"v0.1.1-rc.19", "0.1.1019"},
	{"v0.1.1", "0.1.1999"},
	{"v0.1.2-rc.1", "0.1.2001"},
	{"v0.1.2-rc.998", "0.1.2998"},
	{"0.0.1", "0.0.1999"}, // what the Windows workflow builds
	{"v0.1.0-rc.19", "0.1.19"},
	{"v0.1.0", "0.1.999"},
	{"v1.2.3-rc4", "1.2.3004"},
	{"v255.255.64", "255.255.64999"},
	{"v0.01.002-rc.03", "0.1.2003"},
	{"v0.1.1-rc.18-5-gabc1234", "0.1.1018"}, // a rehearsal after a tag
	{"v0.1.1-12-gabcdef0123-dirty", "0.1.1999"},
}

var refusedWindowsVersions = []string{
	"", "v0.1", "0.1.1.1", "abc1234", "dev", "v0.1.1-", "V0.1.1",
	"v0.1.65", "v0.1.65-rc.1", "v256.0.0", "v0.256.0",
	"v0.1.1-rc.999", "v0.1.1-rc.0", "v0.1.1-rc", "v0.1.1-beta.1", "v0.1.1-RC.1", "v0.1.1+meta", "v0.1.1-rc.1.2",
	"v0.1.1-rc.1-5-gXYZ1234", "v0.1.1-rc.1 ", " v0.1.1", "v1234567.0.0",
}

func TestWindowsInstallerVersion(t *testing.T) {
	for _, c := range windowsVersions {
		if got, err := WindowsInstallerVersion(c.version); err != nil || got != c.want {
			t.Errorf("%q: %q %v, want %q", c.version, got, err, c.want)
		}
	}
	for _, v := range append(refusedWindowsVersions, "v0.1.1\n", "v0.1.1-rc.1\n") {
		if got, err := WindowsInstallerVersion(v); err == nil {
			t.Errorf("%q is %s", v, got)
		}
	}
}

// installerNumbers takes an MSI's version apart, and checks that it fits one.
func installerNumbers(t *testing.T, v string) []int {
	t.Helper()
	var out []int
	for i, f := range strings.Split(v, ".") {
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 || i < 2 && n > 255 || n > 65535 {
			t.Fatalf("%s does not fit an MSI", v)
		}
		out = append(out, n)
	}
	if len(out) != 3 {
		t.Fatalf("%s is not three numbers", v)
	}
	return out
}

// Windows Installer and Burn order the numbers as releases are ordered, and
// every version from v0.1.1-rc.19 on upgrades what the builds before the
// numbering installed, which carried 0.1.1 for each release candidate of
// v0.1.1.
func TestWindowsInstallerVersionOrder(t *testing.T) {
	var versions []string
	for _, xy := range []string{"0.1", "0.2", "1.0"} {
		for _, z := range []int{0, 1, 2, 9, 10, 63, 64} {
			base := "v" + xy + "." + strconv.Itoa(z)
			versions = append(versions, base)
			for _, n := range []int{1, 2, 9, 10, 18, 19, 99, 100, 997, 998} {
				versions = append(versions, base+"-rc."+strconv.Itoa(n))
			}
		}
	}
	legacy := installerNumbers(t, "0.1.1")
	for _, a := range versions {
		va, err := WindowsInstallerVersion(a)
		if err != nil {
			t.Fatalf("%s: %v", a, err)
		}
		na := installerNumbers(t, va)
		if c, _ := CompareZygoteVersions(a, "v0.1.1-rc.19"); c >= 0 && slices.Compare(na, legacy) <= 0 {
			t.Errorf("%s is %s, not above the 0.1.1 of the builds before", a, va)
		}
		for _, b := range versions {
			vb, _ := WindowsInstallerVersion(b)
			want, _ := CompareZygoteVersions(a, b)
			if got := slices.Compare(na, installerNumbers(t, vb)); got != want {
				t.Errorf("%s (%s) vs %s (%s): %d, want %d", a, va, b, vb, got, want)
			}
		}
	}
}

// windows/msi/version.ps1, which build.ps1 uses, numbers versions as
// WindowsInstallerVersion does. It runs where PowerShell is installed, as on
// GitHub's runners.
func TestWindowsInstallerVersionScript(t *testing.T) {
	shell, err := exec.LookPath("pwsh")
	if err != nil {
		if shell, err = exec.LookPath("powershell"); err != nil {
			t.Skip("no PowerShell")
		}
	}
	script, err := filepath.Abs(filepath.Join("..", "windows", "msi", "version.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	var in, want []string
	for _, c := range windowsVersions {
		in, want = append(in, c.version), append(want, c.want)
	}
	for _, v := range refusedWindowsVersions {
		in, want = append(in, v), append(want, "refused")
	}
	// The last is not empty, so that -split keeps the empty one.
	in, want = append(in, "v0.1.1"), append(want, "0.1.1999")
	cmd := exec.CommandContext(t.Context(), shell, "-NoProfile", "-NonInteractive", "-Command", //nolint:gosec // PowerShell, from PATH
		". $env:HTC_VERSION_PS1; foreach ($v in $env:HTC_VERSIONS -split \"`n\") { try { ConvertTo-InstallerVersion $v } catch { 'refused' } }")
	cmd.Env = append(os.Environ(), "HTC_VERSION_PS1="+script, "HTC_VERSIONS="+strings.Join(in, "\n"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", shell, err, out)
	}
	got := strings.Fields(strings.ReplaceAll(string(out), "\r", ""))
	if len(got) != len(want) {
		t.Fatalf("%d answers for %d versions:\n%s", len(got), len(want), out)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%q: version.ps1 says %s, release.WindowsInstallerVersion %s", in[i], got[i], want[i])
		}
	}
}
