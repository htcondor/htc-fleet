package server

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
	"github.com/htcondor/htc-fleet/internal/fleetd/pkgrepo"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/release"
)

// stateOutdated is the state of a machine whose htc-zygote is too old for
// its release. It comes before what that causes: a release refused, rolled
// back or failing.
const stateOutdated = "outdated"

// outdatedState is the state of a host whose htc-zygote is too old for the
// release of its profile: what is wrong, and what to do.
func (s *Server) outdatedState(h *store.Host, a *assignment) webState {
	why := a.refusal(a.releaseName())
	text := strings.ToUpper(why[:1]) + why[1:] + ". " + s.zygoteFix(h, a.MinZygote) + " Until then it keeps its previous configuration."
	return webState{stateOutdated, "busy", text}
}

// zygoteFix says how a host's htc-zygote comes to be need or later, or newer
// than it is if need is empty.
func (s *Server) zygoteFix(h *store.Host, need string) string {
	if takesTurn(h) {
		st, snap := s.update.Load(), s.snapshot()
		switch {
		case st == nil || st.update == nil || st.update.Version == h.Machine.Zygote || release.ZygoteOlder(st.update.Version, need):
			return "It updates itself, but this service has no htc-zygote new enough to offer."
		case !st.rollout.StoppedAt.IsZero():
			return "It updates itself, but the update to " + st.update.Version + " is stopped."
		case snap == nil || !snap.Fleet.Updates.For(h.Profile):
			return "It updates itself, but it is not included in the update to " + st.update.Version + "."
		case slices.Contains(st.rollout.Excused, h.ID) && s.offer(h) == nil:
			return "It updates itself, but it could not install " + st.update.Version + "; Update now tries again."
		}
		return "It updates itself to " + st.update.Version + "."
	}
	lead := "It does not update itself."
	if h.Status != nil && h.Status.SelfUpdate == api.SelfUpdateOff {
		lead = "Its own settings keep it from updating itself."
	}
	if cmd := s.zygoteCommand(h); cmd != "" {
		return lead + " On the machine, run: " + cmd
	}
	if packaged(h) {
		return lead + " Install the newer package of htc-zygote on it."
	}
	return lead + " Update htc-zygote on the machine."
}

// packaged reports whether a package looks after a host's htc-zygote, as
// far as its report tells.
func packaged(h *store.Host) bool {
	st := h.Status
	return st != nil && (st.SelfUpdate == api.SelfUpdatePackage || api.InstallsPackages(st.SelfUpdate) || st.PackageUpdates)
}

// The package managers' commands that update htc-zygote from the service's
// repository.
const (
	aptUpgrade = "sudo apt-get update && sudo apt-get install --only-upgrade htc-zygote"
	dnfUpgrade = "sudo dnf upgrade --refresh htc-zygote"
)

// outdatedCommand is what to run on the machine to update its htc-zygote,
// when it is too old for its release and does not update itself, or "".
func (s *Server) outdatedCommand(h *store.Host, a *assignment) string {
	if !a.outdated() || takesTurn(h) {
		return ""
	}
	return s.zygoteCommand(h)
}

// zygoteCommand is what to run on a Linux machine whose htc-zygote is a
// package to update it from the service's repository, adding the
// repository first, or "" if that is not known. The kind of package goes by
// the name of the system; where that does not tell, both are given.
func (s *Server) zygoteCommand(h *store.Host) string {
	if isMac(h) || h.Machine.Host == release.HostWSL || !packaged(h) {
		return ""
	}
	repos := s.repositoryOffers(s.packages())
	command := func(format string) string {
		if repos[format] == "" {
			return ""
		}
		if format == builds.RPM {
			return rpmKeyCommand(s.cfg.PublicURL) + " && sudo curl -fsSLo /etc/yum.repos.d/htc-fleet.repo " + repos[format] + " && " + dnfUpgrade
		}
		return "sudo curl -fsSLo /etc/apt/sources.list.d/htc-fleet.sources " + repos[format] + " && " + aptUpgrade
	}
	if kind := packageKind(h.Machine.OS); kind != "" {
		return command(kind)
	}
	deb, rpm := command(builds.Deb), command(builds.RPM)
	if deb == "" || rpm == "" {
		return deb + rpm
	}
	return deb + " (Debian or Ubuntu), or " + rpm + " (RHEL, Fedora or Rocky)"
}

// rpmKeyCommand writes the release keys that the service serves where the
// dnf repository file names them.
func rpmKeyCommand(service string) string {
	return "sudo curl -fsSL --create-dirs -o " + pkgrepo.DNFKeyPath + " " + service + pkgrepo.Path + pkgrepo.ReleaseKeyFile
}

var (
	debSystems = regexp.MustCompile(`(?i)\b(debian|ubuntu|mint|pop!_os|raspbian|elementary|zorin|kali)\b`)
	rpmSystems = regexp.MustCompile(`(?i)\b(red hat|rhel|rocky|alma|almalinux|centos|fedora|oracle|amazon linux|scientific)\b`)
)

// packageKind is builds.Deb or builds.RPM for a system of the name, as
// os-release's PRETTY_NAME gives it, or "" if the name does not tell.
func packageKind(system string) string {
	switch {
	case debSystems.MatchString(system):
		return builds.Deb
	case rpmSystems.MatchString(system):
		return builds.RPM
	}
	return ""
}

// runsTooOld reports whether the htc-zygote of a host is older than the
// release that it says it runs needs.
func (s *Server) runsTooOld(h *store.Host) bool {
	snap := s.snapshot()
	if snap == nil || h.Status == nil || h.Status.ReleaseDigest == "" {
		return false
	}
	for _, r := range snap.Releases {
		if r.Digest == h.Status.ReleaseDigest {
			return release.ZygoteOlder(h.Machine.Zygote, r.MinZygote)
		}
	}
	return false
}

// outdatedNotes are the hosts whose outdated state the log has: by host, its
// text. A host is logged again when the text changes, or when it comes to be
// outdated again.
type outdatedNotes struct {
	mu    sync.Mutex
	texts map[string]string
}

// note says whether the host's state is to be logged: it is outdated with
// a text that was not logged for it last.
func (n *outdatedNotes) note(id string, st webState) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if st.Key != stateOutdated {
		delete(n.texts, id)
		return false
	}
	if n.texts == nil {
		n.texts = map[string]string{}
	}
	if n.texts[id] == st.Text {
		return false
	}
	n.texts[id] = st.Text
	return true
}

// noteOutdated logs a warning when a host comes to be outdated, once.
func (s *Server) noteOutdated(h *store.Host) {
	if h.State != store.StateActive {
		return
	}
	a := s.assignment(h)
	if a == nil {
		return
	}
	st := s.condition(h, a)
	if s.outdated.note(h.ID, st) {
		s.log.Warn("a machine's htc-zygote is too old for its release", "host", h.ID, "label", h.Label, "zygote", h.Machine.Zygote,
			"release", a.releaseName(), "min_zygote", a.MinZygote, "state", st.Text)
	}
}
