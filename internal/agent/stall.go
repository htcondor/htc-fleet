package agent

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// overrunBy is how long a job of the engine may go on past its limit
	// before it counts as stuck. Its context has ended by then.
	overrunBy = time.Minute
	// stallAfter is how long the engine's loop may go without finishing a
	// round before it counts as stuck. A round waits stepLimit at most, and
	// the slowest work of a step, looking at Docker and removing what jobs
	// left behind, ends within its own timeouts of 20 and 30 seconds.
	stallAfter = 5 * time.Minute
	// restartAfter is how long the loop may stay stuck before the agent
	// restarts itself. Restarts so far apart never make crashLimit in
	// crashWindow by themselves, and people have 10 minutes to look at the
	// problem first.
	restartAfter = 3 * stallAfter
	// watchEvery is how often the watchdog looks.
	watchEvery = 15 * time.Second
	// dumpPause is the least time between two dumps of the goroutines that
	// the watchdog makes by itself.
	dumpPause = 30 * time.Minute
	// maxDump is the most of the goroutines' stacks that goes into the log.
	maxDump = 256 << 10
	// dumpPart is the most of a dump in one line of the log, as the log
	// quotes it; the collector cuts lines at maxLogText.
	dumpPart = 6 << 10
)

// watchdog notices when the engine is stuck: a job that runs well past its
// limit, or a loop that finishes no round. It looks from a goroutine of its
// own, as the loop may be what is stuck, and writes the stacks of all
// goroutines into the log.
type watchdog struct {
	log *slog.Logger
	// told is called when the problem comes or goes.
	told func()
	// restart is called, once, when the loop has been stuck for
	// restartAfter, after the goroutines are in the log. It does not return.
	restart func(why string)

	mu    sync.Mutex
	jobs  map[*job]struct{}
	round time.Time // when the loop last finished a round
	phase string    // what the loop does now
	// stuck is when the loop was found stuck, and problem says so; both are
	// empty while it moves.
	stuck   time.Time
	problem string
	dumped  time.Time // the last dump that the watchdog made by itself
	dumps   int       // counts dumps, to tell their lines apart
	// restarting is set once restart has been called.
	restarting bool
}

// job is work that engine.start runs on the side.
type job struct {
	about, what string
	began       time.Time
	limit       time.Duration
	told        bool
}

// The phases of the engine's loop, as "stuck while ...".
const (
	phaseStep    = "taking a step"
	phasePublish = "reporting a step"
	phaseWait    = "waiting"
	phaseResult  = "dealing with the end of a job"
)

func newWatchdog(log *slog.Logger) *watchdog {
	return &watchdog{log: log, told: func() {}, restart: func(string) {}, jobs: map[*job]struct{}{}}
}

// begin notes that a job starts.
func (d *watchdog) begin(about, what string, limit time.Duration) *job {
	j := &job{about: about, what: what, began: time.Now(), limit: limit}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.jobs[j] = struct{}{}
	return j
}

// end notes that a job's work has returned.
func (d *watchdog) end(j *job) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.jobs, j)
}

// enter notes what the loop does now.
func (d *watchdog) enter(phase string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.phase = phase
}

// done notes that the loop finished a round, and ends the problem if it was
// stuck.
func (d *watchdog) done() {
	now := time.Now()
	d.mu.Lock()
	stuck, since := !d.stuck.IsZero(), d.round
	d.round, d.phase, d.stuck, d.problem = now, "", time.Time{}, ""
	d.mu.Unlock()
	if stuck {
		d.log.Info("the engine's loop moves again", "stuck_for", now.Sub(since).Round(time.Second))
		d.told()
	}
}

// trouble says why the engine is stuck, if it is.
func (d *watchdog) trouble() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.problem
}

// run looks every watchEvery until ctx ends.
func (d *watchdog) run(ctx context.Context) {
	d.mu.Lock()
	d.round = time.Now()
	d.mu.Unlock()
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			d.look()
		}
	}
}

// look warns of each job that has run past its limit, and of the loop when
// it is stuck, once each, and dumps the goroutines unless it did so lately.
func (d *watchdog) look() {
	now := time.Now()
	d.mu.Lock()
	var late []job
	for j := range d.jobs {
		if !j.told && now.Sub(j.began) >= j.limit+overrunBy {
			j.told = true
			late = append(late, *j)
		}
	}
	stalled := d.stuck.IsZero() && now.Sub(d.round) >= stallAfter
	phase, since := d.phase, d.round
	if stalled {
		d.stuck = now
		d.problem = fmt.Sprintf("the agent's engine has been stuck since %s, while %s; the agent's log has its goroutines",
			since.UTC().Format(time.RFC3339), phase)
	}
	last := d.dumped
	dump := (len(late) > 0 || stalled) && (last.IsZero() || now.Sub(last) >= dumpPause)
	restart := !d.stuck.IsZero() && !d.restarting && now.Sub(since) >= restartAfter
	if restart {
		d.restarting = true
		// The goroutines of this stall are in the log, unless the last dump
		// was before it began.
		dump = dump || !last.After(since)
	}
	if dump {
		d.dumped = now
	}
	d.mu.Unlock()
	var why []string
	for _, j := range late {
		d.log.Warn("a job of the engine has run past its limit", "about", j.about, "what", j.what,
			"limit", j.limit, "running", now.Sub(j.began).Round(time.Second))
		why = append(why, j.what+" "+j.about+" ran past its limit")
	}
	if stalled {
		d.log.Warn("the engine's loop is stuck", "while", phase, "since", since, "for", now.Sub(since).Round(time.Second))
		why = append(why, "the engine's loop is stuck while "+phase)
		d.told()
	}
	if restart {
		why = append(why, "the engine's loop has been stuck while "+phase+" for "+now.Sub(since).Round(time.Second).String())
	}
	switch {
	case dump && restart:
		d.dump(slog.LevelError, strings.Join(why, "; "))
	case dump:
		d.dump(slog.LevelWarn, strings.Join(why, "; "))
	case len(why) > 0 && !restart:
		d.log.Warn("the goroutines are not written again so soon", "last", last, "next_after", last.Add(dumpPause))
	}
	if restart {
		d.log.Error("restarting htc-zygote, as its engine's loop is stuck", "while", phase, "since", since,
			"for", now.Sub(since).Round(time.Second))
		d.restart(fmt.Sprintf("its engine's loop was stuck while %s for %s", phase, now.Sub(since).Round(time.Second)))
	}
}

// dump writes the stacks of all goroutines into the log: a line that says
// why, then the stacks in parts that each fit in a line.
func (d *watchdog) dump(level slog.Level, why string) {
	text, cut := stacks(maxDump)
	parts := splitLines(text, dumpPart)
	d.mu.Lock()
	d.dumps++
	n := d.dumps
	d.mu.Unlock()
	ctx := context.Background()
	d.log.Log(ctx, level, "goroutines", "why", why, "dump", n, "goroutines", runtime.NumGoroutine(),
		"bytes", len(text), "cut", cut, "parts", len(parts))
	for i, p := range parts {
		d.log.Log(ctx, level, "goroutines", "dump", n, "part", i+1, "of", len(parts), "stacks", p)
	}
}

// stacks returns the stacks of all goroutines, at most limit bytes of them
// in whole lines, and whether that cut them short.
func stacks(limit int) (string, bool) {
	buf := make([]byte, limit+1)
	n := runtime.Stack(buf, true)
	if n <= limit {
		return string(buf[:n]), false
	}
	text := buf[:limit]
	if i := bytes.LastIndexByte(text, '\n'); i >= 0 {
		text = text[:i+1]
	}
	return string(text), true
}

// splitLines splits text into parts of whole lines, each at most limit bytes
// once quoted as the log quotes it. A line too long by itself is cut.
func splitLines(text string, limit int) []string {
	var parts []string
	var part strings.Builder
	size := 0
	flush := func() {
		if part.Len() > 0 {
			parts = append(parts, part.String())
			part.Reset()
			size = 0
		}
	}
	for line := range strings.SplitAfterSeq(text, "\n") {
		for line != "" {
			piece := line
			if quoted(piece) > limit {
				// A quoted byte takes at most four.
				i := limit / 4
				for i > 1 && !utf8.RuneStart(line[i]) {
					i--
				}
				piece = line[:i]
			}
			line = line[len(piece):]
			cost := quoted(piece)
			if size+cost > limit {
				flush()
			}
			part.WriteString(piece)
			size += cost
		}
	}
	flush()
	return parts
}

// quoted is how long text is once quoted, without the quotes.
func quoted(text string) int { return len(strconv.Quote(text)) - 2 }
