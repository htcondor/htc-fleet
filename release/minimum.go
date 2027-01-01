package release

import (
	"cmp"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// A minimum version is the lowest version of a release, or of htc-zygote,
// that a machine accepts. It has the shape that ValidZygoteVersion takes,
// such as v1.2.3 or v1.2.3-rc.4, and versions are ordered as
// CompareZygoteVersions orders them. Empty means no minimum. A build after a
// tag, as git describe names it, such as v1.2.3-rc.4-5-gabc1234, comes just
// after that tag and before the next one.

// describedRE is the version of a build after a tag, as git describe
// --dirty gives it: the tag, the number of commits since it, and the commit.
var describedRE = regexp.MustCompile(`^(.+)-([0-9]{1,6})-(g[0-9a-f]{4,40})(-dirty)?$`)

// minimumBase is the tag that stands for version where it is compared with a
// minimum: that of a build after a tag, or version itself. As a minimum is a
// tag, a build is at or above one exactly when its tag is.
func minimumBase(version string) string {
	if m := describedRE.FindStringSubmatch(version); m != nil && ValidZygoteVersion(m[1]) {
		return m[1]
	}
	return version
}

// CheckMinimumVersion reports whether v is empty or a version that may be a
// minimum.
func CheckMinimumVersion(v string) error {
	if v != "" && !ValidZygoteVersion(v) {
		return fmt.Errorf("%q is not a version such as v1.2.3 or v1.2.3-rc.4", v)
	}
	return nil
}

// BelowMinimum says why version is not accepted where minimum is the lowest
// that is, or returns "" if it is accepted: minimum is empty, or version is
// at or above it. A build after a tag is as its tag. A version that cannot be
// ordered, such as dev, is not accepted where there is a minimum.
func BelowMinimum(version, minimum string) string {
	if minimum == "" {
		return ""
	}
	c, ok := CompareZygoteVersions(minimumBase(version), minimum)
	switch {
	case !ok:
		return fmt.Sprintf("version %s cannot be compared with the minimum version %s", version, minimum)
	case c < 0:
		return fmt.Sprintf("version %s is below the minimum version %s", version, minimum)
	}
	return ""
}

// HigherMinimum is the higher of two minimums; one that is empty or not of
// the shape gives way to the other.
func HigherMinimum(a, b string) string { return LaterZygote(a, b) }

// CappedMinimum is minimum, lowered to running if running is below it: a
// minimum that never excludes the version that runs. A build after a tag is
// lowered to as its tag. It is empty if either is empty or cannot be ordered.
func CappedMinimum(minimum, running string) string {
	running = minimumBase(running)
	c, ok := CompareZygoteVersions(minimum, running)
	switch {
	case !ok:
		return ""
	case c > 0:
		return running
	}
	return minimum
}

// packageDescribedRE is the release of the package of a build after a tag,
// as packaging/version.sh writes it, without its leading "0.": the tag's
// prerelease, if any, the number of commits and the commit.
var packageDescribedRE = regexp.MustCompile(`^(?:(.+)\.)?([0-9]{1,6})\.(g[0-9a-f]{4,40})(\.dirty)?$`)

// PackageBelowMinimum is BelowMinimum for the version and release of a
// package, as PackageVersion and packaging/version.sh give them: 1.2.3-1 is
// v1.2.3, 1.2.3-0.rc.4 is v1.2.3-rc.4, and 1.2.3-0.rc.4.5.gabc1234 is
// v1.2.3-rc.4-5-gabc1234.
func PackageBelowMinimum(pkg, minimum string) string {
	return BelowMinimum(packageDescribe(pkg), minimum)
}

// packageDescribe is the git describe that a package's version and release
// were made from, or pkg itself if they are not of a release or a build.
func packageDescribe(pkg string) string {
	tag, rel, _ := strings.Cut(pkg, "-")
	v := "v" + tag
	pre, ok := strings.CutPrefix(rel, "0.")
	switch m := packageDescribedRE.FindStringSubmatch(pre); {
	case ok && m != nil:
		if m[1] != "" {
			v += "-" + m[1]
		}
		v += "-" + m[2] + "-" + m[3] + strings.ReplaceAll(m[4], ".", "-")
	case ok:
		v += "-" + pre
	case rel != "1":
		v = pkg // not of a release
	}
	return v
}

// ComparePackageVersions orders the versions and releases of two packages as
// the versions they were made from, a build after a tag coming after it and
// before the next tag, and later builds after earlier ones. It returns -1, 0
// or +1, and false if either cannot be ordered.
func ComparePackageVersions(a, b string) (int, bool) {
	x, i, okA := describedAs(packageDescribe(a))
	y, j, okB := describedAs(packageDescribe(b))
	if !okA || !okB {
		return 0, false
	}
	if c, ok := CompareZygoteVersions(x, y); !ok || c != 0 {
		return c, ok
	}
	return cmp.Compare(i, j), true
}

// describedAs is the tag of a version and the number of commits since it.
func describedAs(v string) (tag string, commits int, ok bool) {
	if m := describedRE.FindStringSubmatch(v); m != nil && ValidZygoteVersion(m[1]) {
		commits, _ = strconv.Atoi(m[2])
		return m[1], commits, true
	}
	return v, 0, ValidZygoteVersion(v)
}
