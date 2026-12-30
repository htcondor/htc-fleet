package service

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/htcondor/htc-fleet/internal/glance"
	"github.com/htcondor/htc-fleet/windows/wsl"
)

// switchRefusal says why c may not pause or resume lending, or nothing.
// Administrators may, as root does; anybody else only in the session at the
// PC's screen, and only while ZYGOTE_WSL_USERS_MAY_PAUSE is True.
func switchRefusal(c Client, s *wsl.Settings) string {
	switch {
	case c.Admin:
		return ""
	case s == nil || !s.UsersMayPause:
		return "only administrators may pause or resume lending on this PC"
	case !c.Console:
		return "only the person at this PC's screen may pause or resume lending"
	case !wsl.ValidSID(c.SID):
		return "who is asking cannot be told"
	}
	return ""
}

// glanceFor is how the PC stands for c: htc-zygote's glance as c's account
// sees it, or while htc-zygote cannot say, the service's own view, in which
// lending cannot be paused or resumed. An htc-zygote too old to answer a
// glance still tells how it stands, from its status.
func (s *Service) glanceFor(ctx context.Context, c Client, settings *wsl.Settings) glance.Glance {
	sh := s.sharedGlance(ctx)
	g := sh.g
	news := ""
	s.mu.Lock()
	if sh.ok {
		last := g.For("")
		s.lastGlance = &last
	}
	if sh.ok && !sh.older {
		s.glanceTrouble = ""
	} else if s.conn != nil && sh.trouble != "" && sh.trouble != s.glanceTrouble {
		s.glanceTrouble, news = sh.trouble, sh.trouble
	}
	if !sh.ok {
		v := s.view()
		v.silent = silence(sh.trouble)
		g = ownGlance(s.lastGlance, settings, v)
	}
	s.mu.Unlock()
	if news != "" {
		s.logf("htc-zygote does not say how the PC stands: %s", news)
	}
	off := "lending cannot be paused or resumed until htc-zygote answers"
	switch {
	case sh.older:
		g.Note = strings.TrimSpace(g.Note + " " + sentence(silence(sh.trouble)))
		off = switchRefusal(c, settings)
		if off == "" && !c.Admin {
			off = olderZygoteSwitch
		}
	case sh.ok:
		who := ""
		if wsl.ValidSID(c.SID) {
			who = c.SID
		}
		g = g.For(who)
		off = switchRefusal(c, settings)
		if off == "" && !c.Admin {
			off = s.linkRefusal()
		}
	}
	g.SwitchOff = sentence(off)
	return g
}

// olderZygoteSwitch is why the person at the screen may not pause or resume
// lending while htc-zygote is older than the service.
const olderZygoteSwitch = "htc-zygote in the distribution is older than htc-wsl and cannot pause or resume lending for the person at the screen until it has updated itself; an administrator can"

// linkRefusal says why nobody but an administrator may pause or resume
// lending: until the service knows that the distribution's link is the
// package's, which passes on who is at the screen. Else nothing.
func (s *Service) linkRefusal() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.linkCurrent {
		return ""
	}
	return "the service has yet to update the distribution's htc-wsl-link, and until it has only an administrator may pause or resume lending"
}

// GlanceTime bounds one "htc-zygote glance" that the service asks.
const GlanceTime = 20 * time.Second

// sharedGlance is one glance from htc-zygote for everybody, root's, which
// names the account at the screen that paused: at most one is asked at a
// time, and an answer serves for Timing.Glance, until the link changes, or
// until a pause or resume.
func (s *Service) sharedGlance(ctx context.Context) sharedGlance {
	for {
		s.mu.Lock()
		c, sh := s.conn, s.shared
		fresh := sh.conn == c && sh.asked.After(s.glanceStale)
		if c != nil && fresh && sh.refresh == nil && time.Since(sh.asked) < s.Timing.Glance {
			s.mu.Unlock()
			return sh
		}
		if c == nil {
			s.mu.Unlock()
			return sharedGlance{}
		}
		if wait := sh.refresh; wait != nil {
			s.mu.Unlock()
			select {
			case <-wait:
			case <-ctx.Done():
				return sharedGlance{}
			}
			// The answer that it waited for serves, unless it is out of
			// date already.
			s.mu.Lock()
			sh = s.shared
			fresh = sh.conn == c && sh.asked.After(s.glanceStale)
			s.mu.Unlock()
			if fresh {
				return sh
			}
			continue
		}
		asked, done := time.Now(), make(chan struct{})
		s.shared.refresh = done
		s.mu.Unlock()

		// The client that asks may hang up; the others wait for the answer.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), GlanceTime)
		got := s.askGlance(rctx)
		cancel()
		got.conn, got.asked = c, asked
		s.mu.Lock()
		s.shared = got
		close(done)
		s.mu.Unlock()
		return got
	}
}

// askGlance asks htc-zygote for its glance, or if it is too old to have
// one, for its status.
func (s *Service) askGlance(ctx context.Context) sharedGlance {
	var lines []string
	code, err := s.commandAs(ctx, Glance, "", func(l string) { lines = append(lines, l) })
	g, ok := parseGlance(lines)
	if ok && err == nil && code == 0 {
		return sharedGlance{g: g, ok: true}
	}
	trouble := strings.Join(lines, "; ")
	if err != nil {
		trouble = err.Error()
	}
	if trouble == "" {
		trouble = "exit " + strconv.Itoa(code)
	}
	if !strings.Contains(trouble, olderZygote) {
		return sharedGlance{trouble: trouble}
	}
	lines = nil
	code, err = s.commandAs(ctx, Overview, "", func(l string) { lines = append(lines, l) })
	if g, ok := overviewGlance(lines); ok && err == nil && code == 0 {
		return sharedGlance{g: g, ok: true, older: true, trouble: trouble}
	}
	return sharedGlance{trouble: trouble}
}

// sharedGlance is htc-zygote's last glance for everybody.
type sharedGlance struct {
	conn    *linkConn // the link that answered
	asked   time.Time // when it was asked
	g       glance.Glance
	ok      bool
	older   bool          // htc-zygote is too old for a glance, and g is from its status
	trouble string        // why htc-zygote did not answer a glance
	refresh chan struct{} // closed when the glance that is being asked has its answer
}

// glanceOutdated has the next glance ask htc-zygote again: the PC was
// paused or resumed.
func (s *Service) glanceOutdated() {
	s.mu.Lock()
	s.glanceStale = time.Now()
	s.mu.Unlock()
}

// silence is why htc-zygote does not answer a glance, from what went wrong,
// when an older part in the distribution cannot: the link, which the service
// replaces when it next starts it, or htc-zygote, which updates itself.
func silence(trouble string) string {
	switch {
	case strings.Contains(trouble, "no such command: "+Glance):
		return "the distribution's htc-wsl-link is older than htc-wsl and cannot say how the PC stands; the service replaces it the next time it starts the distribution's link"
	case strings.Contains(trouble, olderZygote):
		return "htc-zygote in the distribution is older than htc-wsl and cannot say how the PC stands; it answers once it has updated itself"
	}
	return ""
}

// olderZygote is what an htc-zygote that has no glance says when asked for
// one.
const olderZygote = `there is no command "` + Glance + `"`

// Overview is the link's command for "htc-zygote status -json", which an
// htc-zygote too old for a glance answers.
const Overview = "overview"

// overview is what overviewGlance reads of "htc-zygote status -json".
type overview struct {
	Service           string `json:"service"`
	ServiceProblem    string `json:"service_problem"`
	Enrolled          bool   `json:"enrolled"`
	Revoked           bool   `json:"revoked"`
	EnrolledElsewhere string `json:"enrolled_elsewhere"`
	ScreenPause       int    `json:"screen_pause"`
	Awaiting          *struct {
		Ended string `json:"ended"`
	} `json:"awaiting"`
	WaitsAt       string `json:"waits_at"`
	HostID        string `json:"host_id"`
	DockerProblem string `json:"docker_problem"`
	Idle          string `json:"idle"`
	Status        struct {
		OwnerPaused bool `json:"owner_paused"`
	} `json:"status"`
	Activity *struct {
		State string `json:"state"`
		Why   string `json:"why"`
	} `json:"activity"`
}

// overviewGlance is how the machine stands from what "htc-zygote status
// -json" printed, as htc-zygote's own glance would say for root, without
// the account at the screen that paused.
func overviewGlance(lines []string) (glance.Glance, bool) {
	start := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "{") })
	if start < 0 {
		return glance.Glance{}, false
	}
	var o overview
	if err := json.Unmarshal([]byte(strings.Join(lines[start:], "\n")), &o); err != nil {
		return glance.Glance{}, false
	}
	g := glance.Glance{Service: o.Service, Connected: o.Enrolled && !o.Revoked, EnrolledElsewhere: o.EnrolledElsewhere, WaitsAt: o.WaitsAt}
	if g.Connected && o.HostID != "" && strings.HasPrefix(o.Service, "https://") {
		g.MachinePage = strings.TrimRight(o.Service, "/") + "/machines/" + o.HostID
	}
	set := func(state, reason string) { g.State, g.Reason = state, reason }
	act := o.Activity
	switch {
	case o.Revoked:
		set(glance.NotWorking, "the fleet has removed this machine")
	case o.EnrolledElsewhere != "":
		set(glance.NotConnected, "checking that the fleet knows this machine")
	case !o.Enrolled && o.Awaiting != nil && o.Awaiting.Ended == "refused":
		set(glance.NotConnected, "staff turned this machine down")
	case !o.Enrolled && o.Awaiting != nil && o.Awaiting.Ended == "lapsed":
		set(glance.NotConnected, "staff did not approve this machine in time")
	case !o.Enrolled && o.Awaiting != nil:
		set(glance.Waiting, "waiting for staff to approve this machine")
	case !o.Enrolled:
		set(glance.NotConnected, "this machine is not connected to a fleet")
	case o.Status.OwnerPaused:
		g.PausedBy = glance.PausedByOther
		if o.ScreenPause == 0 {
			g.PausedBy = glance.PausedByAdministrator
		}
		set(glance.Paused, glance.PausedReasons[g.PausedBy])
	case o.DockerProblem != "":
		set(glance.NotWorking, "the programs that run jobs cannot be started")
	case o.Idle != "":
		set(glance.NotWorking, o.Idle)
	case act == nil:
		set(glance.Lending, "starting")
	case act.State == "problem":
		set(glance.NotWorking, act.Why)
	case act.State == "paused":
		set(glance.Paused, act.Why)
	case act.State == "working":
		set(glance.Lending, "running jobs for others")
	case act.State == "ready":
		set(glance.Lending, "ready for jobs")
	default:
		set(glance.Lending, act.Why)
	}
	if g.Reason == "" {
		g.Reason = map[string]string{glance.Lending: "lending", glance.Paused: "paused", glance.NotWorking: "not working"}[g.State]
	}
	g.Reason = sentence(g.Reason)
	if g.Connected && o.ServiceProblem != "" {
		g.Note = sentence("the fleet cannot be reached at the moment")
	}
	return g, g.State != ""
}

// parseGlance reads htc-zygote's Glance from what "htc-zygote glance"
// printed: JSON on its last line.
func parseGlance(lines []string) (glance.Glance, bool) {
	var g glance.Glance
	if len(lines) == 0 {
		return g, false
	}
	err := json.Unmarshal([]byte(lines[len(lines)-1]), &g)
	return g, err == nil && g.State != ""
}

// serviceView is what the service itself knows of the distribution, for a
// Glance while htc-zygote cannot say.
type serviceView struct {
	running bool
	step    string // what the service does while the distribution does not run
	problem string // why it does not run, or why htc-zygote does not
	advice  string // what to do about problem, if someone must
	silent  string // why htc-zygote does not answer, when that is known
}

// view is the service's own view. s.mu is held.
func (s *Service) view() serviceView {
	v := serviceView{running: s.conn != nil, step: s.step, problem: s.lastErr, advice: s.advice}
	if v.running {
		v.step, v.problem, v.advice = "", s.state.problem, ""
	}
	return v
}

// ownGlance is how the PC stands while htc-zygote cannot say: not working,
// with the service's problem or step as the reason and what to do as the
// note, and what htc-zygote last said of the fleet.
func ownGlance(last *glance.Glance, settings *wsl.Settings, v serviceView) glance.Glance {
	var g glance.Glance
	if last != nil {
		g = glance.Glance{Service: last.Service, Connected: last.Connected, MachinePage: last.MachinePage,
			EnrolledElsewhere: last.EnrolledElsewhere, WaitsAt: last.WaitsAt}
	} else if settings != nil {
		g.Service = settings.URL
	}
	g.State = glance.NotWorking
	switch {
	case v.problem != "":
		g.Reason = v.problem
	case !v.running && v.step != "":
		g.Reason = "the distribution is not running: " + v.step
	case !v.running:
		g.Reason = "the distribution is not running"
	case v.silent != "":
		g.Reason = v.silent
	default:
		g.Reason = "htc-zygote in the distribution does not answer"
	}
	g.Reason = sentence(g.Reason)
	if v.advice != "" {
		g.Note = sentence("what to do: " + v.advice)
	}
	return g
}

// sentence makes words a sentence. A first word with a hyphen, such as
// htc-zygote, is a name, and keeps its case.
func sentence(s string) string {
	s = strings.TrimSuffix(strings.TrimSpace(s), ".")
	if s == "" {
		return ""
	}
	if first, _, _ := strings.Cut(s, " "); strings.Contains(first, "-") {
		return s + "."
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r) + "."
}
