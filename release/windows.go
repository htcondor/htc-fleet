package release

import (
	"fmt"
	"regexp"
	"strconv"
)

// windowsVersionRE is a version that WindowsInstallerVersion takes: x.y.z or
// x.y.z-rc.N, with or without a leading v, or a build after such a tag as
// git describe names it. windows/msi/version.ps1 has the same expression.
var windowsVersionRE = regexp.MustCompile(`\Av?([0-9]{1,6})\.([0-9]{1,6})\.([0-9]{1,6})(?:-rc\.?([0-9]{1,6}))?(?:-[0-9]{1,6}-g[0-9a-f]{4,40}(?:-dirty)?)?\z`)

// The largest patch number and release candidate that WindowsInstallerVersion
// numbers: the third number of an MSI's version is below 65536.
const (
	maxWindowsPatch = 64
	maxWindowsRC    = 998
)

// WindowsInstallerVersion is the version that the Windows MSI and setup
// program of a release carry. Windows Installer compares only the first three
// numbers of an MSI's version, the first two below 256 and the third below
// 65536, and upgrades only to a higher one; Burn orders the setup program's
// version the same way. The third number holds the release candidate: for
// x.y.z-rc.N it is z*1000+N, N from 1 to 998, and for x.y.z it is z*1000+999,
// so v0.1.1-rc.18 is 0.1.1018 and v0.1.1 is 0.1.1999. A build after a tag has
// the tag's number. Any other version, a z above 64 and an N above 998 are
// errors. windows/msi/version.ps1, which build.ps1 uses, is the same.
//
// The builds before this numbering carried x.y.z alone, so every release
// candidate of 0.1.1 was 0.1.1; every version from v0.1.1-rc.19 on is above
// that.
func WindowsInstallerVersion(version string) (string, error) {
	m := windowsVersionRE.FindStringSubmatch(version)
	if m == nil {
		return "", fmt.Errorf("the version %q is not one such as v1.2.3 or v1.2.3-rc.4", version)
	}
	var n [4]int
	for i := range n {
		n[i], _ = strconv.Atoi(m[i+1]) // digits, or empty for a final version
	}
	major, minor, patch, rc := n[0], n[1], n[2], n[3]
	switch {
	case major > 255 || minor > 255:
		return "", fmt.Errorf("the version %q does not fit an MSI: its first two numbers must be below 256", version)
	case patch > maxWindowsPatch:
		return "", fmt.Errorf("the version %q does not fit an MSI: its third number must be at most %d", version, maxWindowsPatch)
	case m[4] == "":
		rc = maxWindowsRC + 1
	case rc < 1 || rc > maxWindowsRC:
		return "", fmt.Errorf("the version %q does not fit an MSI: its release candidate must be from 1 to %d", version, maxWindowsRC)
	}
	return fmt.Sprintf("%d.%d.%d", major, minor, patch*1000+rc), nil
}
