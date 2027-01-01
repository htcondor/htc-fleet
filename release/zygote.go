package release

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// zygoteVersionRE is the shape of a released htc-zygote's version, such as
// v1.2.3 or v1.2.3-rc.4.
var zygoteVersionRE = regexp.MustCompile(`^v([0-9]{1,6})\.([0-9]{1,6})\.([0-9]{1,6})(?:-([A-Za-z]{1,16})\.?([0-9]{0,6}))?$`)

// ValidZygoteVersion reports whether v has the shape of a released
// htc-zygote's version, such as v1.2.3 or v1.2.3-rc.4.
func ValidZygoteVersion(v string) bool { return zygoteVersionRE.MatchString(v) }

// zygoteVersion is a version of that shape, taken apart. A version without a
// prerelease has final set.
type zygoteVersion struct {
	nums  [3]int
	final bool
	label string
	n     int // -1 where the prerelease has no number
}

func parseZygoteVersion(v string) (zygoteVersion, bool) {
	m := zygoteVersionRE.FindStringSubmatch(v)
	if m == nil {
		return zygoteVersion{}, false
	}
	var out zygoteVersion
	for i := range out.nums {
		out.nums[i], _ = strconv.Atoi(m[i+1])
	}
	out.final, out.label, out.n = m[4] == "", m[4], -1
	if m[5] != "" {
		out.n, _ = strconv.Atoi(m[5])
	}
	return out, true
}

// CompareZygoteVersions orders two versions of htc-zygote as semantic
// versions do: by number, a prerelease before its final version, and rc.2
// before rc.10. It returns -1, 0 or +1, and false if either is not of the
// shape that ValidZygoteVersion takes.
func CompareZygoteVersions(a, b string) (int, bool) {
	x, okA := parseZygoteVersion(a)
	y, okB := parseZygoteVersion(b)
	if !okA || !okB {
		return 0, false
	}
	if c := slices.Compare(x.nums[:], y.nums[:]); c != 0 {
		return c, true
	}
	switch {
	case x.final && y.final:
		return 0, true
	case x.final:
		return 1, true
	case y.final:
		return -1, true
	}
	return cmp.Or(strings.Compare(x.label, y.label), cmp.Compare(x.n, y.n)), true
}

// ZygoteOlder reports whether the version have is older than need. A version
// that is empty or not of the shape of a release's, such as that of a
// development build, is not known to be older: it is false then.
func ZygoteOlder(have, need string) bool {
	c, ok := CompareZygoteVersions(have, need)
	return ok && c < 0
}

// LaterZygote is the later of two versions; one that is empty or not of the
// shape gives way to the other.
func LaterZygote(a, b string) string {
	if c, ok := CompareZygoteVersions(a, b); ok && c < 0 || !ValidZygoteVersion(a) {
		return b
	}
	return a
}

// The first versions of htc-zygote that ran releases that use each thing.
const (
	zygoteIsolation  = "v0.1.0-rc.7"
	zygotePool       = "v0.1.0-rc.10"
	zygoteFormatConf = "v0.1.0-rc.12"
	zygotePlatform   = "v0.1.0-rc.13" // and processes
	zygoteHost       = "v0.1.0-rc.14"
	zygoteReport     = "v0.1.0-rc.14"
	zygoteDNS        = "v0.1.0-rc.19"
	// zygoteUserns dropped the userns rule from AppArmor profiles where
	// apparmor_parser cannot parse it, as in Ubuntu 22.04.
	zygoteUserns     = "v0.1.0-rc.19"
	zygoteDockerJobs = "v0.1.0"
	zygoteHostID     = "v0.1.1-rc.18"
	// zygoteMinimum is the first that keeps minimum versions; a minimum
	// version of htc-zygote may not be below it.
	zygoteMinimum = "v0.1.1-rc.18"
)

// ZygoteNeeded is the oldest htc-zygote that runs the release, as far as
// what the release uses tells, and the use that needs it; both are empty if
// nothing does. A release may need a later one for what this does not see;
// its Requirements say so.
func (r *Release) ZygoteNeeded() (version, why string) {
	need := func(v, what string) {
		if version == "" || ZygoteOlder(version, v) {
			version, why = v, what
		}
	}
	if r.Isolation != nil {
		need(zygoteIsolation, "isolation")
		for _, z := range r.Isolation.Zones {
			if slices.ContainsFunc(z.Reach, func(x Reach) bool { return x.Pool }) {
				need(zygotePool, "the pool exception of zone "+z.Name)
			}
		}
	}
	if r.Format == FormatConf {
		need(zygoteFormatConf, "release format 2")
	}
	if r.Platform != "" {
		need(zygotePlatform, "platform "+r.Platform)
	}
	if r.Host != "" {
		need(zygoteHost, "host "+r.Host)
	}
	for _, c := range r.Components {
		if c.IsProcess() {
			need(zygotePlatform, "process "+c.Name)
		}
		if len(c.Report) > 0 {
			need(zygoteReport, "the report command of component "+c.Name)
		}
		if len(c.DNS) > 0 {
			need(zygoteDNS, "the name servers of component "+c.Name)
		}
		if HasUsernsRule(c.AppArmor) {
			need(zygoteUserns, "the userns rule of the AppArmor profile of component "+c.Name)
		}
		if c.DockerJobs != nil {
			need(zygoteDockerJobs, "the Docker socket for the jobs of component "+c.Name)
		}
	}
	if r.UsesHostID() {
		need(zygoteHostID, "the host layer")
	}
	if r.MinimumVersion != "" || r.ZygoteMinimumVersion != "" {
		need(zygoteMinimum, "a minimum version")
	}
	return version, why
}

// HasUsernsRule reports whether an AppArmor profile has the rule for user
// namespaces, which AppArmor 3, as in Ubuntu 22.04, cannot parse. It finds
// the rule as htc-zygote does when it drops it.
func HasUsernsRule(profile string) bool {
	for line := range strings.Lines(profile) {
		if rule := strings.TrimSpace(line); rule == "userns," || strings.HasPrefix(rule, "userns ") && strings.HasSuffix(rule, ",") {
			return true
		}
	}
	return false
}
