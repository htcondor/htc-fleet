package service

import (
	"context"
	"encoding/json"
	"strings"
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

// glanceFor is how the PC stands for c: what htc-zygote says for c's
// account, or while it cannot say, the service's own view, in which lending
// cannot be paused or resumed.
func (s *Service) glanceFor(ctx context.Context, c Client, settings *wsl.Settings) glance.Glance {
	screen := ""
	if wsl.ValidSID(c.SID) {
		screen = c.SID
	}
	var lines []string
	code, err := s.commandAs(ctx, Glance, screen, func(l string) { lines = append(lines, l) })
	g, ok := parseGlance(lines)
	ok = ok && err == nil && code == 0
	news := ""
	s.mu.Lock()
	if ok {
		last := g
		s.lastGlance, s.glanceTrouble = &last, ""
	} else {
		trouble := strings.Join(lines, "; ")
		if err != nil {
			trouble = err.Error()
		}
		if s.conn != nil && trouble != s.glanceTrouble {
			s.glanceTrouble, news = trouble, trouble
		}
		g = ownGlance(s.lastGlance, settings, s.view())
	}
	s.mu.Unlock()
	if news != "" {
		s.logf("htc-zygote does not say how the PC stands: %s", news)
	}
	off := "lending cannot be paused or resumed until htc-zygote answers"
	if ok {
		off = switchRefusal(c, settings)
	}
	g.SwitchOff = sentence(off)
	return g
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
