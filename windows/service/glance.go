package service

import (
	"context"
	"encoding/json"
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
// lending cannot be paused or resumed.
func (s *Service) glanceFor(ctx context.Context, c Client, settings *wsl.Settings) glance.Glance {
	g, ok, trouble := s.sharedGlance(ctx)
	news := ""
	s.mu.Lock()
	if ok {
		last := g.For("")
		s.lastGlance, s.glanceTrouble = &last, ""
	} else {
		if s.conn != nil && trouble != "" && trouble != s.glanceTrouble {
			s.glanceTrouble, news = trouble, trouble
		}
		v := s.view()
		v.silent = silence(trouble)
		g = ownGlance(s.lastGlance, settings, v)
	}
	s.mu.Unlock()
	if news != "" {
		s.logf("htc-zygote does not say how the PC stands: %s", news)
	}
	off := "lending cannot be paused or resumed until htc-zygote answers"
	if ok {
		who := ""
		if wsl.ValidSID(c.SID) {
			who = c.SID
		}
		g = g.For(who)
		off = switchRefusal(c, settings)
	}
	g.SwitchOff = sentence(off)
	return g
}

// glanceTime bounds one "htc-zygote glance".
const glanceTime = 20 * time.Second

// sharedGlance is one glance from htc-zygote for everybody, root's, which
// names the account at the screen that paused: at most one is asked at a
// time, and an answer serves for Timing.Glance, until the link changes, or
// until a pause or resume. It says whether htc-zygote answered, and if not
// what went wrong.
func (s *Service) sharedGlance(ctx context.Context) (glance.Glance, bool, string) {
	for {
		s.mu.Lock()
		c, sh := s.conn, s.shared
		fresh := sh.conn == c && sh.asked.After(s.glanceStale)
		if c != nil && fresh && sh.refresh == nil && time.Since(sh.asked) < s.Timing.Glance {
			s.mu.Unlock()
			return sh.g, sh.ok, sh.trouble
		}
		if c == nil {
			s.mu.Unlock()
			return glance.Glance{}, false, ""
		}
		if wait := sh.refresh; wait != nil {
			s.mu.Unlock()
			select {
			case <-wait:
			case <-ctx.Done():
				return glance.Glance{}, false, ""
			}
			// The answer that it waited for serves, unless it is out of
			// date already.
			s.mu.Lock()
			sh = s.shared
			fresh = sh.conn == c && sh.asked.After(s.glanceStale)
			s.mu.Unlock()
			if fresh {
				return sh.g, sh.ok, sh.trouble
			}
			continue
		}
		asked, done := time.Now(), make(chan struct{})
		s.shared.refresh = done
		s.mu.Unlock()

		// The client that asks may hang up; the others wait for the answer.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), glanceTime)
		var lines []string
		code, err := s.commandAs(rctx, Glance, "", func(l string) { lines = append(lines, l) })
		cancel()
		g, ok := parseGlance(lines)
		ok = ok && err == nil && code == 0
		trouble := ""
		if !ok {
			trouble = strings.Join(lines, "; ")
			if err != nil {
				trouble = err.Error()
			}
			if trouble == "" {
				trouble = "exit " + strconv.Itoa(code)
			}
		}
		s.mu.Lock()
		s.shared = sharedGlance{conn: c, asked: asked, g: g, ok: ok, trouble: trouble}
		close(done)
		s.mu.Unlock()
		return g, ok, trouble
	}
}

// sharedGlance is htc-zygote's last glance for everybody.
type sharedGlance struct {
	conn    *linkConn // the link that answered
	asked   time.Time // when it was asked
	g       glance.Glance
	ok      bool
	trouble string        // why htc-zygote did not answer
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
	case strings.Contains(trouble, `there is no command "`+Glance+`"`):
		return "htc-zygote in the distribution is older than htc-wsl and cannot say how the PC stands; it answers once it has updated itself"
	}
	return ""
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
