package release

import (
	"fmt"
	"strings"
)

// A minimum version is the lowest version of a release, or of htc-zygote,
// that a machine accepts. It has the shape that ValidZygoteVersion takes,
// such as v1.2.3 or v1.2.3-rc.4, and versions are ordered as
// CompareZygoteVersions orders them. Empty means no minimum.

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
// at or above it. A version that cannot be ordered, such as that of a
// development build, is not accepted where there is a minimum.
func BelowMinimum(version, minimum string) string {
	if minimum == "" {
		return ""
	}
	c, ok := CompareZygoteVersions(version, minimum)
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
// minimum that never excludes the version that runs. It is empty if either
// is empty or cannot be ordered.
func CappedMinimum(minimum, running string) string {
	c, ok := CompareZygoteVersions(minimum, running)
	switch {
	case !ok:
		return ""
	case c > 0:
		return running
	}
	return minimum
}

// PackageBelowMinimum is BelowMinimum for the version and release of a
// package, as PackageVersion gives them: 1.2.3-1 is v1.2.3, and 1.2.3-0.rc.4
// is v1.2.3-rc.4.
func PackageBelowMinimum(pkg, minimum string) string {
	tag, rel, _ := strings.Cut(pkg, "-")
	v := "v" + tag
	if pre, ok := strings.CutPrefix(rel, "0."); ok {
		v += "-" + pre
	} else if rel != "1" {
		v = pkg // not of a release
	}
	return BelowMinimum(v, minimum)
}
