// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package report

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/logs"
)

// logDir is where HTCondor's logs are; another in a test.
var logDir = htcep.Logs

const (
	// tailBytes is how much of the end of a log is read.
	tailBytes = 256 << 10
	// crashes in a row, each soon after its start, make a daemon failing.
	crashes = 3
	// stableAfter is how long a daemon runs before its exit is not a crash
	// soon after its start, and before it has recovered from those before.
	stableAfter = 10 * time.Minute
)

// daemonLogs are the logs of the master's daemons, by their names in
// DAEMON_LIST.
var daemonLogs = map[string]string{"STARTD": "StartLog", "SHARED_PORT": "SharedPortLog", "CCB": "CcbLog"}

var (
	logStamp     = regexp.MustCompile(`^([0-9]{2}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}) (?:\(pid:[0-9]+\) )?`)
	masterStarts = regexp.MustCompile(`\*\* condor_master \(CONDOR_MASTER\) STARTING UP$`)
	// daemonStarted and daemonExited are what the master writes as it starts
	// a daemon and once the daemon has exited.
	daemonStarted = regexp.MustCompile(`Started (?:DaemonCore )?process "([^" ]+)[^"]*", pid and pgroup = ([0-9]+)`)
	daemonExited  = regexp.MustCompile(`The ([A-Z0-9_]+) \(pid ([0-9]+)\) (exited with status ([0-9]+).*|died due to .*|was killed because it was no longer responding.*)$`)
	errorLine     = regexp.MustCompile(`\bERROR "`)
)

// logLine is a line of one of HTCondor's logs: when it was written, and the
// rest of it.
type logLine struct {
	at   time.Time
	text string
}

// tail is the whole lines at the end of a log, those with a time.
func tail(path string) []logLine {
	f, err := os.Open(path) //nolint:gosec // one of HTCondor's logs
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	from := max(0, fi.Size()-tailBytes)
	b, err := io.ReadAll(io.NewSectionReader(f, from, fi.Size()-from))
	if err != nil {
		return nil
	}
	text := string(b)
	if from > 0 {
		_, text, _ = strings.Cut(text, "\n") // the rest of a line
	}
	var out []logLine
	for line := range strings.Lines(text) {
		if !strings.HasSuffix(line, "\n") {
			break // still being written
		}
		m := logStamp.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		at, err := time.ParseInLocation("01/02/06 15:04:05", m[1], time.Local)
		if err != nil {
			continue
		}
		out = append(out, logLine{at, strings.TrimRight(line[len(m[0]):], "\r\n")})
	}
	return out
}

// daemonRuns are what the master's log says of one daemon.
type daemonRuns struct {
	streak  int       // crashes in a row, each soon after its start
	started time.Time // of the run that ended last, if it is known
	exited  time.Time // when it ended
	how     string    // how, as the master says it
	since   time.Time // when it started again, if it did
}

// master reads what the master's log says of its daemons since the master
// last started.
func master(lines []logLine) map[string]*daemonRuns {
	type start struct {
		path string
		at   time.Time
	}
	daemons := map[string]*daemonRuns{}
	pids := map[string]start{}
	names := map[string]string{} // of the daemons, by their programs
	for _, l := range lines {
		if masterStarts.MatchString(l.text) {
			daemons, pids, names = map[string]*daemonRuns{}, map[string]start{}, map[string]string{}
			continue
		}
		if m := daemonStarted.FindStringSubmatch(l.text); m != nil {
			pids[m[2]] = start{m[1], l.at}
			if d := daemons[names[m[1]]]; d != nil {
				d.since = l.at
			}
			continue
		}
		m := daemonExited.FindStringSubmatch(l.text)
		if m == nil {
			continue
		}
		d := daemons[m[1]]
		if d == nil {
			d = &daemonRuns{}
			daemons[m[1]] = d
		}
		s, known := pids[m[2]]
		if known {
			names[s.path] = m[1]
		}
		failed := m[4] != "0"
		soon := !known || l.at.Sub(s.at) < stableAfter
		switch {
		case failed && soon:
			d.streak++
		case failed:
			d.streak = 1
		default:
			d.streak = 0
		}
		d.started, d.exited, d.how, d.since = s.at, l.at, m[3], time.Time{}
	}
	return daemons
}

// lastError is the last ERROR line that a daemon wrote in a run, as it may be
// shown, or "".
func lastError(name string, d *daemonRuns) string {
	log, ok := daemonLogs[name]
	if !ok {
		return ""
	}
	from := d.started
	if from.IsZero() {
		from = d.exited.Add(-stableAfter)
	}
	found := ""
	for _, l := range tail(filepath.Join(logDir, log)) {
		if l.at.Before(from.Add(-time.Second)) || l.at.After(d.exited.Add(2*time.Second)) || !errorLine.MatchString(l.text) {
			continue
		}
		found = l.text
	}
	if found == "" {
		return ""
	}
	return logs.Clean(strings.ToLower(name), found)
}

// failing says which of the master's daemons keeps exiting soon after each
// start, and why, or "". A daemon has recovered once it has run for
// stableAfter since it last exited.
func failing(now time.Time) string {
	var worst string
	var d *daemonRuns
	for name, runs := range master(tail(filepath.Join(logDir, "MasterLog"))) {
		if runs.streak < crashes || (!runs.since.IsZero() && now.Sub(runs.since) >= stableAfter) {
			continue
		}
		if d == nil || runs.exited.After(d.exited) || (runs.exited.Equal(d.exited) && name < worst) {
			worst, d = name, runs
		}
	}
	if d == nil {
		return ""
	}
	why := fmt.Sprintf("the %s exited %d times in a row soon after it started (last: %s)", worst, d.streak, d.how)
	if e := lastError(worst, d); e != "" {
		why += ": " + e
	}
	return why
}
