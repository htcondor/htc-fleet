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

// Package report says what this execution point does, for htc-zygote: lines
// of Name = Value.
//
// CpusBusy and GpusBusy are what running jobs have. BytesIn and BytesOut are
// what HTCondor's file transfer moved into and out of jobs since the
// container started: the startd counts them as jobs end, and the report adds
// what it counted before the startd last started.
//
// JobsDone and JobsCut count the jobs that ran here and ended since the
// container started, from the startd's history, as the starter saw them: a
// job is cut short if the startd preempted it or drained it away, if its
// starter failed, if it had not ended when its starter did, or if its ad in
// the history is not as the startd writes one. A job that
// ended on its own is done, whatever its exit status. One that never ran
// counts as neither. Jobs lists the last of them, newest first, as JSON: each
// one's access point, ID and project, when it started and ended, and whether
// it was done or cut; nothing of who ran it or what it ran.
//
// JobsBlockedBy and JobsReason say why no job may start: what owner-probe
// says, of the categories that decide the machine's state; that owner-probe
// has yet to run; that the startd has yet to start or does not answer; or
// that what the VPN waits for could not be read. When the central manager's
// name, CONDOR_HOST, has not resolved in this container in two reports in a
// row, they say that first, as a fault, with the name servers that this
// container asks and those that the guard lets it reach.
//
// Ready says whether the startd is up: it answers, and has slots. It is false
// before the self-test has passed and the startd has started, too. Failing
// says which of HTCondor's daemons the master keeps starting again, as it has
// exited three times in a row, each within ten minutes of its start, and has
// not run for ten minutes since; it says how the daemon last exited and the
// last ERROR line that it wrote then, from the master's log and the
// daemon's own. It is the reason too while the startd does not answer.
package report

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/release"
)

var (
	slotAttrs   = []string{"State", "Activity", "Cpus", "GPUs", "JobsBlockedBy", "JobsBlockedReason"}
	daemonAttrs = []string{"DaemonStartTime", "TotalTransferInputMB", "TotalTransferOutputMB"}
)

// most is more of anything than a report may say; past it a value is
// unknown.
const most = 1 << 53

// Where the report keeps what it has counted. All of it goes with the
// container.
var (
	// historyPath is STARTD_HISTORY.
	historyPath = filepath.Join(htcep.Logs, "startd_history")
	// countedPath keeps the counts of the history read so far.
	countedPath = filepath.Join(htcep.Local, "history-counted.json")
	// movedPath keeps the bytes the startd counted before it last started,
	// and what it said last.
	movedPath = filepath.Join(htcep.Local, "bytes-moved.json")
	// endedPath keeps the jobs that ended last.
	endedPath = filepath.Join(htcep.Local, "jobs-ended.json")
)

const (
	first = 1 << 16          // how far into a history file its first ad's banner must be
	list  = 10               // jobs that the report lists at most
	room  = 3500             // bytes that the report takes at most: htc-zygote refuses 4096
	text  = 128              // bytes of an access point's name or a project's at most
	limit = 12 * time.Second // how long the report may take
)

// What the report reads, which tests replace.
var (
	readFile   = os.ReadFile
	vpnWaiting = htcep.VPNWaiting
	// command is the output of a command that is killed at ctx's end, and
	// whether it succeeded.
	command = func(ctx context.Context, name string, args ...string) (string, bool) {
		cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // HTCondor's tools
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		return string(out), err == nil
	}
	historyOf = func() (done, cut int64, jobs []job) { return history(historyPath, countedPath, endedPath) }
)

// Main prints the report.
func Main([]string) int {
	for _, line := range lines(report(time.Now().Add(limit))) {
		fmt.Println(line)
	}
	return 0
}

// field is a line of the report: its name, and a value that is an int64, a
// string, or the jobs as a []job.
type field struct {
	name  string
	value any
}

// timeout is the context for a command, which ends in time for the report to
// end by deadline, or in 100 ms if that is later.
func timeout(deadline time.Time) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), max(100*time.Millisecond, time.Until(deadline)))
}

// startd is the startd's own address, or "".
func startd(deadline time.Time) string {
	ctx, cancel := timeout(deadline)
	defer cancel()
	out, ok := command(ctx, "condor_config_val", "STARTD_ADDRESS_FILE")
	path := strings.TrimSpace(out)
	if !ok || path == "" {
		return ""
	}
	b, _ := readFile(path)
	line, _, _ := strings.Cut(string(b), "\n")
	if line = strings.TrimSuffix(line, "\r"); !strings.HasPrefix(line, "<") {
		return ""
	}
	return line
}

// classAd is a ClassAd as condor_status -json writes it, with numbers as
// json.Number.
type classAd map[string]any

// query is the ads that the startd answers with, and whether it answers.
func query(deadline time.Time, address string, attrs []string, daemon bool) ([]classAd, bool) {
	args := []string{"-direct", address, "-json", "-attributes", strings.Join(attrs, ",")}
	if daemon {
		args = append([]string{"-startd"}, args...)
	}
	ctx, cancel := timeout(deadline)
	defer cancel()
	out, ok := command(ctx, "condor_status", args...)
	if !ok {
		return nil, false
	}
	if strings.TrimSpace(out) == "" {
		return nil, true
	}
	var ads []classAd
	dec := json.NewDecoder(strings.NewReader(out))
	dec.UseNumber()
	if dec.Decode(&ads) != nil || ads == nil || dec.Decode(new(any)) != io.EOF {
		return nil, false
	}
	return ads, true
}

// float is a number of an ad, and whether it is a finite one.
func float(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	return f, err == nil
}

// whole is a count from an ad, or 0.
func whole(v any) int64 {
	if v == true {
		return 1
	}
	if f, ok := float(v); ok && f > 0 && f < most {
		return int64(f)
	}
	return 0
}

// megabytes is the bytes of a number of MB in an ad, and whether it is one.
func megabytes(v any) (int64, bool) {
	if f, ok := float(v); ok && f >= 0 && f < most>>20 {
		return int64(math.RoundToEven(f * (1 << 20))), true
	}
	return 0, false
}

// measure is what jobs have, and why none may start, from the startd's slot
// ads.
func measure(slots []classAd) []field {
	var cpus, gpus int64
	var blocked classAd
	for _, s := range slots {
		if s["State"] == "Claimed" && (s["Activity"] == "Busy" || s["Activity"] == "Retiring") {
			cpus = min(cpus+whole(s["Cpus"]), most)
			gpus = min(gpus+whole(s["GPUs"]), most)
		}
		if _, ok := s["JobsBlockedBy"].(string); ok && blocked == nil {
			blocked = s
		}
	}
	out := []field{{"CpusBusy", cpus}, {"GpusBusy", gpus}, {"Ready", len(slots) > 0}}
	switch {
	case len(slots) == 0:
		return append(out, field{"JobsBlockedBy", "fault"}, field{"JobsReason", "the startd has no slots"})
	case blocked == nil:
		return append(out, field{"JobsBlockedBy", "starting"}, field{"JobsReason", "the machine has yet to see whether jobs may start"})
	}
	var reasons []htcep.Reason
	for c := range strings.SplitSeq(blocked["JobsBlockedBy"].(string), ",") {
		if c = strings.TrimSpace(c); c != "" {
			reasons = append(reasons, htcep.Reason{Category: c})
		}
	}
	var categories []string
	for _, r := range htcep.FirstBlocked(reasons) {
		if !slices.Contains(categories, r.Category) {
			categories = append(categories, r.Category)
		}
	}
	why, _ := blocked["JobsBlockedReason"].(string)
	if len(categories) == 0 {
		why = ""
	}
	return append(out, field{"JobsBlockedBy", strings.Join(categories, ", ")}, field{"JobsReason", why})
}

// movedCounts is what bytes-moved.json holds: when the startd started and
// the bytes it said last, and those it counted before it last started.
type movedCounts struct {
	Start     int64 `json:"start"`
	In        int64 `json:"in"`
	Out       int64 `json:"out"`
	BeforeIn  int64 `json:"before_in"`
	BeforeOut int64 `json:"before_out"`
}

// moved is the bytes moved into and out of jobs since the container started,
// from the startd's own ad, or none if it did not answer. The startd counts
// from zero each time it starts.
func moved(path string, daemon []classAd) (in, out int64) {
	var was movedCounts
	if readJSON(path, &was) != nil || min(was.In, was.Out, was.BeforeIn, was.BeforeOut) < 0 ||
		max(was.In, was.Out, was.BeforeIn, was.BeforeOut) > most {
		was = movedCounts{}
	}
	var a classAd
	if len(daemon) > 0 {
		a = daemon[0]
	}
	nowIn, ok1 := megabytes(a["TotalTransferInputMB"])
	nowOut, ok2 := megabytes(a["TotalTransferOutputMB"])
	if ok1 && ok2 {
		start := was.Start
		if n, ok := a["DaemonStartTime"].(json.Number); ok {
			if s, err := n.Int64(); err == nil {
				start = s
			}
		}
		if start != was.Start || nowIn < was.In || nowOut < was.Out { // the startd started again
			was.BeforeIn = min(was.BeforeIn+was.In, most)
			was.BeforeOut = min(was.BeforeOut+was.Out, most)
		}
		was.Start, was.In, was.Out = start, nowIn, nowOut
		writeJSON(path, was)
	}
	return min(was.BeforeIn+was.In, most), min(was.BeforeOut+was.Out, most)
}

// readJSON reads a file of JSON into v.
func readJSON(path string, v any) error {
	b, err := readFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// writeJSON writes a file of JSON whole, through a file of its own that it
// renames. What cannot be written is not.
func writeJSON(path string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	temp := fmt.Sprintf("%s.%d", path, os.Getpid())
	if os.WriteFile(temp, b, 0o666) != nil { //nolint:gosec // as the umask allows
		return
	}
	if os.Rename(temp, path) != nil {
		_ = os.Remove(temp)
	}
}

// vpnWaitingBy is what the VPN still waits for, and false if that is not
// known by the deadline: reading the settings runs HTCondor's tools.
func vpnWaitingBy(deadline time.Time) (string, bool) {
	answer := make(chan string, 1)
	ask := vpnWaiting // read here: the goroutine may outlive the deadline
	go func() { answer <- ask() }()
	ctx, cancel := timeout(deadline)
	defer cancel()
	select {
	case waiting := <-answer:
		return waiting, true
	case <-ctx.Done():
		return "", false
	}
}

// report is the values of the report, from wherever they are known. The
// central manager is looked up meanwhile; a lookup that has not ended by the
// deadline, or could not be made, changes nothing.
func report(deadline time.Time) []field {
	type checked struct {
		why string
		ok  bool
	}
	l := lookup{command, readFile, lookupHost, fresh}
	found := make(chan checked, 1)
	go func() {
		why, ok := l.names(deadline)
		found <- checked{why, ok}
	}()
	out := known(deadline)
	ctx, cancel := timeout(deadline)
	defer cancel()
	var c checked
	select {
	case c = <-found:
	case <-ctx.Done():
	}
	if why := tally(c.why, c.ok); why != "" {
		out = withNames(out, why)
	}
	return out
}

// known is the values of the report, but for whether names resolve.
func known(deadline time.Time) []field {
	done, cut, jobs := historyOf()
	out := []field{{"JobsDone", done}, {"JobsCut", cut}, {"Jobs", jobs}}
	failed := failing(time.Now())
	if failed != "" {
		out = append(out, field{"Failing", failed})
	}
	bytes := func(daemon []classAd) {
		in, o := moved(movedPath, daemon)
		out = append(out, field{"BytesIn", in}, field{"BytesOut", o})
	}
	notReady := func(category, why string) []field {
		return append(out, field{"Ready", false}, field{"JobsBlockedBy", category}, field{"JobsReason", why})
	}
	if detected, _ := readFile(filepath.Join(htcep.Local, "detected.conf")); !strings.Contains(string(detected), "ReadyDaemons") {
		bytes(nil)
		waiting, ok := vpnWaitingBy(deadline)
		switch {
		case failed != "":
			return notReady("fault", failed)
		case !ok:
			return notReady("fault", "the VPN's settings could not be read in time")
		case waiting != "":
			return notReady("vpn", "waiting for the VPN: "+waiting)
		}
		return notReady("selftest", "the machine has not passed its self-test")
	}
	address := startd(deadline)
	var slots []classAd
	ok := false
	if address != "" {
		slots, ok = query(deadline, address, slotAttrs, false)
	}
	if !ok {
		bytes(nil)
		return notReady("fault", cmp.Or(failed, "the startd does not answer"))
	}
	daemon, _ := query(deadline, address, daemonAttrs, true)
	bytes(daemon)
	return append(out, measure(slots)...)
}

// compact is v as JSON without spaces or HTML escapes.
func compact(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// printable is a string as the report says it: on one line, without double
// quotes or backslashes, and cut to at most release.MaxReason bytes, which is
// as much of JobsReason as htc-zygote keeps. With the numbers, which are at
// most 16 digits, that leaves room for some of the jobs.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '"':
			return '\''
		case r == '\\':
			return '/'
		case unicode.IsControl(r):
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
	if len(s) <= release.MaxReason {
		return s
	}
	cut := release.MaxReason - len("...")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// lines are the lines of the report, with as many of the jobs as fit in
// room.
func lines(values []field) []string {
	var out []string
	var jobs []job
	for _, f := range values {
		switch v := f.value.(type) {
		case []job:
			jobs = v
		case string:
			out = append(out, fmt.Sprintf(`%s = "%s"`, f.name, printable(v)))
		default:
			out = append(out, fmt.Sprintf("%s = %v", f.name, v))
		}
	}
	space := room
	for _, line := range out {
		space -= len(line) + 1
	}
	for n := len(jobs); n > 0; n-- {
		if line := "Jobs = " + compact(jobs[:n]); len(line)+1 <= space {
			return append(out, line)
		}
	}
	return out
}
