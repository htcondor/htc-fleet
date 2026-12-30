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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// logs writes HTCondor's logs for a test, with times counted back from now.
type logsDir struct {
	t   *testing.T
	now time.Time
	dir string
	log map[string]*strings.Builder
}

func newLogs(t *testing.T) *logsDir {
	t.Helper()
	was := logDir
	t.Cleanup(func() { logDir = was })
	l := &logsDir{t: t, now: time.Now().Truncate(time.Second), dir: t.TempDir(), log: map[string]*strings.Builder{}}
	logDir = l.dir
	return l
}

// at writes a line to a log, ago before now.
func (l *logsDir) at(log string, ago time.Duration, text string) {
	b := l.log[log]
	if b == nil {
		b = &strings.Builder{}
		l.log[log] = b
	}
	fmt.Fprintf(b, "%s %s\n", l.now.Add(-ago).Format("01/02/06 15:04:05"), text)
}

// crash has the master start the startd, and the startd fail at once.
func (l *logsDir) crash(ago time.Duration, pid int) {
	l.at("MasterLog", ago, fmt.Sprintf(`Started DaemonCore process "/usr/sbin/condor_startd", pid and pgroup = %d`, pid))
	l.at("StartLog", ago-time.Second, "(pid:"+fmt.Sprint(pid)+") Error: computed MEMORY <= 0. detected_memory=15852, RESERVED_MEMORY=24576")
	l.at("StartLog", ago-time.Second, `(pid:`+fmt.Sprint(pid)+`) ERROR "Can't compute physical memory." at line 121 in file /build/src/condor_startd.V6/ResAttributes.cpp`)
	l.at("MasterLog", ago-2*time.Second, fmt.Sprintf("The STARTD (pid %d) exited with status 4", pid))
}

func (l *logsDir) failing() string {
	l.t.Helper()
	for name, b := range l.log {
		if err := os.WriteFile(filepath.Join(l.dir, name), []byte(b.String()), 0o600); err != nil {
			l.t.Fatal(err)
		}
	}
	return failing(l.now)
}

const memoryError = `the STARTD exited 3 times in a row soon after it started (last: exited with status 4): ` +
	`ERROR "Can't compute physical memory." at line 121 in file (path)`

func TestADaemonThatKeepsExiting(t *testing.T) {
	l := newLogs(t)
	l.at("MasterLog", time.Hour, "** condor_master (CONDOR_MASTER) STARTING UP")
	l.at("MasterLog", time.Hour, `Started DaemonCore process "/usr/libexec/condor/condor_shared_port", pid and pgroup = 10`)
	l.crash(5*time.Minute, 11)
	l.crash(4*time.Minute, 12)
	if got := l.failing(); got != "" {
		t.Errorf("after two: %q", got)
	}
	l.crash(2*time.Minute, 13)
	if got := l.failing(); got != memoryError {
		t.Errorf("after three: %q", got)
	}
	// Started again, it is failing until it has run for ten minutes.
	l.at("MasterLog", time.Minute, `Started DaemonCore process "/usr/sbin/condor_startd", pid and pgroup = 14`)
	if got := l.failing(); got != memoryError {
		t.Errorf("started again: %q", got)
	}
	l.now = l.now.Add(10 * time.Minute)
	if got := l.failing(); got != "" {
		t.Errorf("recovered: %q", got)
	}
}

func TestANewMasterForgets(t *testing.T) {
	l := newLogs(t)
	for i := range 4 {
		l.crash(time.Duration(10-i)*time.Minute, 20+i)
	}
	if got := l.failing(); !strings.Contains(got, "4 times") {
		t.Errorf("before: %q", got)
	}
	l.at("MasterLog", time.Minute, "** condor_master (CONDOR_MASTER) STARTING UP")
	if got := l.failing(); got != "" {
		t.Errorf("after: %q", got)
	}
}

// Only exits soon after a start count, and only in a row.
func TestExitsThatAreNotCrashes(t *testing.T) {
	l := newLogs(t)
	l.crash(time.Hour, 30)
	l.crash(59*time.Minute, 31)
	l.at("MasterLog", 58*time.Minute, `Started DaemonCore process "/usr/sbin/condor_startd", pid and pgroup = 32`)
	l.at("MasterLog", 40*time.Minute, "The STARTD (pid 32) exited with status 0")
	l.crash(39*time.Minute, 33)
	l.crash(38*time.Minute, 34)
	if got := l.failing(); got != "" {
		t.Errorf("a clean exit between: %q", got)
	}
	l.at("MasterLog", 37*time.Minute, `Started DaemonCore process "/usr/sbin/condor_startd", pid and pgroup = 35`)
	l.at("MasterLog", 20*time.Minute, "The STARTD (pid 35) exited with status 4")
	l.crash(19*time.Minute, 36)
	if got := l.failing(); got != "" {
		t.Errorf("a long run between: %q", got)
	}
	l.crash(18*time.Minute, 37)
	if got := l.failing(); !strings.Contains(got, "3 times") {
		t.Errorf("the long run's crash and two more: %q", got)
	}
}

// A daemon that died without an ERROR line is named with how it ended. An
// ERROR line from an earlier run is not its.
func TestAnExitWithoutAnError(t *testing.T) {
	l := newLogs(t)
	l.crash(5*time.Minute, 40)
	l.crash(4*time.Minute, 41)
	l.at("MasterLog", 3*time.Minute, `Started DaemonCore process "/usr/sbin/condor_startd", pid and pgroup = 42`)
	l.at("MasterLog", 3*time.Minute-5*time.Second, "The STARTD (pid 42) died due to signal 11 (Segmentation fault)")
	want := "the STARTD exited 3 times in a row soon after it started (last: died due to signal 11 (Segmentation fault))"
	if got := l.failing(); got != want {
		t.Errorf("%q", got)
	}
}

// Of two that fail, the one that exited last is named; one without a log of
// its own is named without an ERROR line.
func TestTwoThatFail(t *testing.T) {
	l := newLogs(t)
	for i := range 3 {
		l.crash(time.Duration(10-i)*time.Minute, 50+i)
		l.at("MasterLog", time.Duration(10-i)*time.Minute, fmt.Sprintf(`Started DaemonCore process "/usr/bin/other", pid and pgroup = %d`, 60+i))
		l.at("MasterLog", time.Duration(10-i)*time.Minute-time.Minute, fmt.Sprintf("The OTHER (pid %d) was killed because it was no longer responding", 60+i))
	}
	want := "the OTHER exited 3 times in a row soon after it started (last: was killed because it was no longer responding)"
	if got := l.failing(); got != want {
		t.Errorf("%q", got)
	}
}

// Only the end of a long log is read, from its first whole line.
func TestTheEndOfALongLog(t *testing.T) {
	l := newLogs(t)
	l.at("MasterLog", 2*time.Hour, strings.Repeat("x", 2*tailBytes))
	for i := range 3 {
		l.crash(time.Duration(10-i)*time.Minute, 70+i)
	}
	if got := l.failing(); got != memoryError {
		t.Errorf("%q", got)
	}
	if got := tail(filepath.Join(l.dir, "MasterLog")); len(got) != 6 {
		t.Errorf("%d lines", len(got))
	}
}

// The report says so, and gives it as the reason while the startd does not
// answer.
func TestTheReportSaysWhatFails(t *testing.T) {
	l := newLogs(t)
	for i := range 3 {
		l.crash(time.Duration(10-i)*time.Minute, 80+i)
	}
	l.failing()
	r := newReporter(t)
	got := r.ready(nil, nil)
	if got["Failing"] != memoryError || got["JobsBlockedBy"] != "fault" || got["JobsReason"] != memoryError || got["Ready"] != false {
		t.Errorf("%v", got)
	}
	if got := r.report(startdAnswers{}, ptr(""), ""); got["JobsReason"] != memoryError || got["Ready"] != false {
		t.Errorf("before the startd: %v", got)
	}
	got = r.ready(ptr(slotsJSON), nil)
	if got["Failing"] != memoryError || got["Ready"] != true || got["JobsBlockedBy"] != "" {
		t.Errorf("answering: %v", got)
	}
	got = values(report(time.Now().Add(limit)))
	printed := strings.Join(lines(report(time.Now().Add(limit))), "\n")
	if !strings.Contains(printed, `Failing = "the STARTD exited 3 times in a row soon after it started (last: exited with status 4): ERROR 'Can't compute physical memory.'`) ||
		!strings.Contains(printed, "Ready = true") || got["Failing"] == nil {
		t.Errorf("printed %s", printed)
	}
}

// TestHTCondorsOwnLogs: the lines of htcondor/mini 26.1.0's MasterLog and
// StartLog, whose startd was set to keep more memory than the machine has.
func TestHTCondorsOwnLogs(t *testing.T) {
	old := logDir
	logDir = filepath.Join("testdata", "startd-exits")
	t.Cleanup(func() { logDir = old })
	now, err := time.ParseInLocation("01/02/06 15:04:05", "12/30/26 18:46:30", time.Local)
	if err != nil {
		t.Fatal(err)
	}
	want := `the STARTD exited 5 times in a row soon after it started (last: exited with status 4): ` +
		`ERROR "Can't compute physical memory." at line 121 in file ` +
		`/var/lib/condor/execute/slot2/dir_3248402/scratch/userdir/build-csYInK/BUILD/condor-26.1.0/src/condor_startd.V6/ResAttributes.cpp`
	if got := failing(now); got != want {
		t.Errorf("got %q", got)
	}
	if got := failing(now.Add(time.Hour)); got != want {
		t.Errorf("an hour later, with no start since: %q", got)
	}
}
