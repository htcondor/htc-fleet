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
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/release"
)

const ready = "HasSIF = True\nReadyDaemons = , STARTD\n"

const slotsJSON = `[
 {"State": "Unclaimed", "Activity": "Idle", "Cpus": 12, "GPUs": 0, "JobsBlockedBy": "", "JobsBlockedReason": ""},
 {"State": "Claimed", "Activity": "Busy", "Cpus": 4, "GPUs": 1, "JobsBlockedBy": "", "JobsBlockedReason": ""},
 {"State": "Claimed", "Activity": "Retiring", "Cpus": 2, "GPUs": 0},
 {"State": "Claimed", "Activity": "Idle", "Cpus": 8, "GPUs": 0}]`

// startdAnswers is what condor_config_val and condor_status say in a test:
// slots is nil if the startd does not answer.
type startdAnswers struct {
	slots, daemon *string
}

// fake replaces what the report reads, for a test.
func fake(t *testing.T, a startdAnswers, detected *string, waiting string) {
	t.Helper()
	wasRead, wasVPN, wasCommand, wasHistory, wasMoved := readFile, vpnWaiting, command, historyOf, movedPath
	wasLookup, wasMissed, wasLogs := lookupHost, missedPath, logDir
	t.Cleanup(func() {
		readFile, vpnWaiting, command, historyOf, movedPath = wasRead, wasVPN, wasCommand, wasHistory, wasMoved
		lookupHost, missedPath, logDir = wasLookup, wasMissed, wasLogs
	})
	if logDir == htcep.Logs {
		logDir = t.TempDir()
	}
	missedPath = filepath.Join(t.TempDir(), "names-missed")
	lookupHost = func(context.Context, string) ([]string, error) { return []string{"192.0.2.9"}, nil }
	readFile = func(path string) ([]byte, error) {
		switch path {
		case filepath.Join(htcep.Local, "detected.conf"):
			if detected == nil {
				return nil, os.ErrNotExist
			}
			return []byte(*detected), nil
		case "/run/address":
			return []byte("<10.0.0.1:9618?addrs=x>\nCONDOR\n"), nil
		case resolvConf, htcep.Guard: // not this machine's
			return nil, os.ErrNotExist
		}
		return os.ReadFile(path) //nolint:gosec // a test's file
	}
	vpnWaiting = func() string { return waiting }
	command = func(_ context.Context, name string, args ...string) (string, bool) {
		if name == "condor_config_val" {
			if slices.Contains(args, "CONDOR_HOST") {
				return "cm.example.org\n", true
			}
			return "/run/address\n", true
		}
		if a.slots == nil {
			return "", false
		}
		if slices.Contains(args, "-startd") {
			if a.daemon == nil {
				return "[]", true
			}
			return *a.daemon, true
		}
		return *a.slots, true
	}
	historyOf = func() (int64, int64, []job) { return 3, 1, nil }
}

// values are a report's values, with the jobs as JSON.
func values(fields []field) map[string]any {
	out := map[string]any{}
	for _, f := range fields {
		if jobs, ok := f.value.([]job); ok {
			out[f.name] = compact(jobs)
		} else {
			out[f.name] = f.value
		}
	}
	return out
}

type reporter struct {
	t     *testing.T
	moved string
}

func newReporter(t *testing.T) *reporter {
	return &reporter{t, filepath.Join(t.TempDir(), "bytes-moved.json")}
}

func ptr(s string) *string { return &s }

func (r *reporter) report(a startdAnswers, detected *string, waiting string) map[string]any {
	r.t.Helper()
	fake(r.t, a, detected, waiting)
	movedPath = r.moved
	return values(report(time.Now().Add(limit)))
}

func (r *reporter) ready(slots, daemon *string) map[string]any {
	r.t.Helper()
	return r.report(startdAnswers{slots, daemon}, ptr(ready), "")
}

func TestWhatJobsHave(t *testing.T) {
	got := newReporter(t).ready(ptr(slotsJSON), ptr(`[{"TotalTransferInputMB": 1.5, "TotalTransferOutputMB": 0.25}]`))
	want := map[string]any{"JobsDone": int64(3), "JobsCut": int64(1), "Jobs": "null", "CpusBusy": int64(6), "GpusBusy": int64(1),
		"BytesIn": int64(1572864), "BytesOut": int64(262144), "JobsBlockedBy": "", "JobsReason": "", "Ready": true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
}

func TestWhyNoJobStarts(t *testing.T) {
	r := newReporter(t)
	why := "the owner was active 3 min ago; only 250 MB of memory are free"
	got := r.ready(ptr(fmt.Sprintf(`[{"State": "Unclaimed", "Activity": "Idle", "Cpus": 20, "JobsBlockedBy": "owner, memory", "JobsBlockedReason": %q}]`, why)), nil)
	if got["JobsBlockedBy"] != "owner, memory" || got["JobsReason"] != why || got["CpusBusy"] != int64(0) || got["BytesIn"] != int64(0) {
		t.Errorf("%v", got)
	}
	if got := r.ready(nil, nil); got["JobsBlockedBy"] != "fault" || got["JobsReason"] != "the startd does not answer" {
		t.Errorf("no answer: %v", got)
	}
	if got := r.ready(ptr("[]"), nil); got["JobsBlockedBy"] != "fault" || got["JobsReason"] != "the startd has no slots" {
		t.Errorf("no slots: %v", got)
	}
}

func TestTheReasonGoesWithTheState(t *testing.T) {
	// Only the categories that decide the machine's state, so that the
	// reason is theirs
	got := newReporter(t).ready(ptr(`[{"State": "Unclaimed", "Activity": "Idle", "Cpus": 20, "JobsBlockedBy": "owner, unseen, draining",
		"JobsBlockedReason": "the owner's load is unknown"}]`), nil)
	if got["JobsBlockedBy"] != "unseen" || got["JobsReason"] != "the owner's load is unknown" {
		t.Errorf("%v", got)
	}
}

func TestBeforeOwnerProbe(t *testing.T) {
	got := newReporter(t).ready(ptr(`[{"State": "Unclaimed", "Activity": "Idle", "Cpus": 20}]`), nil)
	if got["JobsBlockedBy"] != "starting" {
		t.Errorf("%v", got)
	}
}

func TestValuesThatCannotBe(t *testing.T) {
	r := newReporter(t)
	got := r.ready(ptr(`[{"State": "Claimed", "Activity": "Busy", "Cpus": "\/Expr(real(\"INF\"))\/", "GPUs": 1e400, "JobsBlockedBy": ""}]`),
		ptr(`[{"TotalTransferInputMB": "\/Expr(real(\"NaN\"))\/", "TotalTransferOutputMB": 1e300}]`))
	for _, name := range []string{"CpusBusy", "GpusBusy", "BytesIn", "BytesOut"} {
		if got[name] != int64(0) {
			t.Errorf("%s = %v", name, got[name])
		}
	}
	slot := `{"State": "Claimed", "Activity": "Busy", "Cpus": 4611686018427387904, "GPUs": true, "JobsBlockedBy": ""}`
	got = r.ready(ptr("["+strings.Repeat(slot+",", 3)+slot+"]"), nil)
	if got["CpusBusy"] != int64(0) || got["GpusBusy"] != int64(4) {
		t.Errorf("%v", got)
	}
}

func TestBytesWhenTheStartdStartsAgain(t *testing.T) {
	r := newReporter(t)
	const mb = 1 << 20
	for i, c := range []struct {
		daemon  string
		noSlots bool
		in, out int64
	}{
		{`[{"DaemonStartTime": 100, "TotalTransferInputMB": 2.0, "TotalTransferOutputMB": 1.0}]`, false, 2 * mb, mb},
		{`[{"DaemonStartTime": 100, "TotalTransferInputMB": 3.0, "TotalTransferOutputMB": 1.0}]`, false, 3 * mb, mb},
		{`[{"DaemonStartTime": 100}]`, false, 3 * mb, mb}, // unknown, not zero
		{`[]`, false, 3 * mb, mb},
		{`[]`, true, 3 * mb, mb},
		{`[{"DaemonStartTime": 200, "TotalTransferInputMB": 0.0, "TotalTransferOutputMB": 0.0}]`, false, 3 * mb, mb},
		{`[{"DaemonStartTime": 200, "TotalTransferInputMB": 5.0, "TotalTransferOutputMB": 0.5}]`, false, 8 * mb, mb + mb/2},
		{`[{"TotalTransferInputMB": 1.0, "TotalTransferOutputMB": 0.5}]`, false, 9 * mb, 2 * mb}, // less: it started again
	} {
		slots := ptr(slotsJSON)
		if c.noSlots {
			slots = nil
		}
		got := r.ready(slots, ptr(c.daemon))
		if got["BytesIn"] != c.in || got["BytesOut"] != c.out {
			t.Errorf("%d: %v %v, want %d %d", i, got["BytesIn"], got["BytesOut"], c.in, c.out)
		}
	}
	if got := r.report(startdAnswers{}, ptr(""), ""); got["BytesIn"] != int64(9*mb) {
		t.Errorf("before the startd: %v", got)
	}
	b, err := os.ReadFile(r.moved)
	if want := `{"start":200,"in":1048576,"out":524288,"before_in":8388608,"before_out":1572864}`; err != nil || string(b) != want {
		t.Errorf("kept %s, %v", b, err)
	}
}

func TestBeforeTheStartd(t *testing.T) {
	r := newReporter(t)
	if got := r.report(startdAnswers{}, ptr(""), ""); got["JobsBlockedBy"] != "selftest" ||
		got["JobsReason"] != "the machine has not passed its self-test" {
		t.Errorf("%v", got)
	}
	got := r.report(startdAnswers{}, nil, "the VPN's broker or its Docker driver is not running")
	want := map[string]any{"JobsDone": int64(3), "JobsCut": int64(1), "Jobs": "null", "BytesIn": int64(0), "BytesOut": int64(0),
		"JobsBlockedBy": "vpn", "JobsReason": "waiting for the VPN: the VPN's broker or its Docker driver is not running", "Ready": false}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
}

func TestInTime(t *testing.T) {
	var given []time.Duration
	was := command
	defer func() { command = was }()
	command = func(ctx context.Context, _ string, _ ...string) (string, bool) {
		d, _ := ctx.Deadline()
		given = append(given, time.Until(d))
		return "", false
	}
	deadline := time.Now().Add(limit)
	startd(deadline)
	query(deadline.Add(-5*time.Second), "<a>", []string{"State"}, false)
	query(deadline.Add(-10*time.Second), "<a>", []string{"State"}, false)
	query(deadline.Add(-20*time.Second), "<a>", []string{"State"}, false)
	if len(given) != 4 || given[0] > limit || given[1] > limit-5*time.Second || given[2] > limit-10*time.Second ||
		given[3] > 100*time.Millisecond || given[3] < 50*time.Millisecond {
		t.Errorf("%v", given)
	}
}

func TestPrinted(t *testing.T) {
	got := lines([]field{{"CpusBusy", int64(2)}, {"JobsBlockedBy", "owner"}, {"JobsReason", "a \"b\"\nc"}})
	if want := []string{"CpusBusy = 2", `JobsBlockedBy = "owner"`, `JobsReason = "a 'b' c"`}; !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
}

func testJob(ap, id, project string) job {
	return job{AP: ap, ID: id, Project: project, Start: 1766156400, End: 1766160000, Ended: "done"}
}

func TestReadByTheAgent(t *testing.T) {
	j := testJob("ap1.example.org", "12.0", "BioLab")
	j.Ended = "cut"
	got, err := release.ParseReport(strings.Join(lines([]field{{"JobsDone", int64(3)}, {"JobsCut", int64(1)}, {"Jobs", []job{j}},
		{"BytesIn", int64(1572864)}, {"BytesOut", int64(0)}, {"CpusBusy", int64(6)}, {"GpusBusy", int64(1)},
		{"JobsBlockedBy", "owner, memory"}, {"JobsReason", `the "owner"`}}), "\n") + "\n")
	want := release.Report{JobsBlockedBy: []string{"owner", "memory"}, JobsReason: "the 'owner'", CpusBusy: 6, GpusBusy: 1, JobsDone: 3,
		JobsCut: 1, BytesIn: 1572864, Jobs: []release.Job{{AP: "ap1.example.org", ID: "12.0", Project: "BioLab",
			Start: time.Unix(1766156400, 0).UTC(), End: time.Unix(1766160000, 0).UTC(), Ended: release.JobCut}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestJobsPrinted(t *testing.T) {
	j := testJob("ap1.example.org", "12.0", `Bio "Lab" <é>`)
	got := lines([]field{{"JobsDone", int64(1)}, {"Jobs", []job{j}}, {"JobsReason", "x"}})
	want := []string{"JobsDone = 1", `JobsReason = "x"`,
		`Jobs = [{"ap":"ap1.example.org","id":"12.0","project":"Bio \"Lab\" <é>","start":1766156400,"end":1766160000,"ended":"done"}]`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
	if got := lines([]field{{"JobsDone", int64(0)}, {"Jobs", []job{}}}); !reflect.DeepEqual(got, []string{"JobsDone = 0"}) {
		t.Errorf("%q", got)
	}
	// The report stays short enough for htc-zygote: the oldest jobs are left
	// out.
	var many []job
	for i := range list {
		many = append(many, testJob(strings.Repeat("a", 128), fmt.Sprintf("%d.0", i), strings.Repeat("p", 128)))
	}
	got = lines([]field{{"JobsReason", strings.Repeat("r", 1000)}, {"Jobs", many}})
	total := 0
	for _, line := range got {
		total += len(line) + 1
	}
	var listed []json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimPrefix(got[len(got)-1], "Jobs = ")), &listed); err != nil {
		t.Fatal(err)
	}
	if total > room || len(listed) == 0 || len(listed) >= list {
		t.Errorf("%d bytes, %d jobs", total, len(listed))
	}
	for i, j := range listed {
		if string(j) != compact(many[i]) {
			t.Errorf("job %d: %s", i, j)
		}
	}
}

// ad is a job's ad as the startd writes it to its history, without the
// banner after it, here one that ran and ended on its own. A change of ""
// leaves the attribute out.
func ad(cluster int, changes ...string) string {
	end := 1766160000 + cluster
	attrs := map[string]string{"BadputCausedByDraining": "false", "BadputCausedByPreemption": "false", "ClusterId": fmt.Sprint(cluster),
		"CompletionDate": fmt.Sprint(end), "Cmd": `"/home/alice/run.sh"`, "Arguments": `"--secret x"`,
		"ExitBySignal": "false", "ExitCode": "0", "GlobalJobId": fmt.Sprintf(`"ap1.example.org#%d.0#1766150000"`, cluster),
		"Iwd": `"/home/alice/work"`, "JobDuration": "61.5", "JobPid": "4242", "JobStartDate": fmt.Sprint(end - 100), "JobStatus": "4",
		"Owner": `"alice"`, "ProcId": "0", "ProjectName": `"BioLab"`, "RemoteWallClockTime": "3600", "StarterExitStatus": "0",
		"User": `"alice@example.org"`}
	for i := 0; i+1 < len(changes); i += 2 {
		attrs[changes[i]] = changes[i+1]
	}
	var names []string
	for name, v := range attrs {
		if v != "" {
			names = append(names, name)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if len(names[i]) != len(names[j]) {
			return len(names[i]) < len(names[j])
		}
		return strings.ToLower(names[i]) < strings.ToLower(names[j])
	})
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%s = %s\n", name, attrs[name])
	}
	return b.String()
}

// withBanners is what the startd adds to a history file that holds before
// as it writes ads: each with its banner, whose Offset is where the file's
// last line starts.
func withBanners(before string, ads ...string) string {
	return withBannersAs(`*** Offset = %d ClusterId = %s ProcId = %s Owner = "alice" CompletionDate = %s CurrentTime = 1766160000`, before, ads...)
}

// withBannersAs is withBanners with banners of the format given.
func withBannersAs(format, before string, ads ...string) string {
	var b strings.Builder
	for _, a := range ads {
		all := before + b.String()
		offset := 0
		if all != "" {
			offset = strings.LastIndexByte(all[:len(all)-1], '\n') + 1
		}
		field := func(name string) string { // the attribute's own line, after any in a value of a shorter name
			if m := regexp.MustCompile(`(?m)^`+name+` = (-?[0-9]+)$`).FindAllStringSubmatch(a, -1); m != nil {
				return m[len(m)-1][1]
			}
			return "-1"
		}
		fmt.Fprintf(&b, "%s"+format+"\n", a, offset, field("ClusterId"), field("ProcId"), field("CompletionDate"))
	}
	return b.String()
}

var (
	adDone      = ad(1)
	adFailed    = ad(2, "ExitCode", "1") // the job's own exit status says nothing of whether it was cut short
	adSegfault  = ad(3, "ExitBySignal", "true", "ExitSignal", "11", "ExitCode", "")
	adPreempted = ad(4, "ExitBySignal", "true", "ExitSignal", "15", "ExitCode", "", "BadputCausedByPreemption", "true")
	adDrained   = ad(5, "BadputCausedByDraining", "true")
	adKilled    = ad(6, "StarterExitStatus", "9", "JobDuration", "")
	adUnended   = ad(7, "JobDuration", "") // an ExitCode from an earlier run, but this one did not end
	adNeverRan  = ad(8, "JobPid", "", "JobStartDate", "", "JobDuration", "", "ExitCode", "", "JobStatus", "3")
)

type historyDir struct {
	t                         *testing.T
	dir, path, counted, ended string
}

func newHistory(t *testing.T) *historyDir {
	dir := t.TempDir()
	return &historyDir{t, dir, filepath.Join(dir, "startd_history"), filepath.Join(dir, "counted.json"), filepath.Join(dir, "ended.json")}
}

func (h *historyDir) write(text string, name string, truncate bool) {
	h.t.Helper()
	flag := os.O_WRONLY | os.O_CREATE | os.O_APPEND
	if truncate {
		flag = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(filepath.Join(h.dir, name), flag, 0o600) //nolint:gosec // a test's file
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(text); err != nil {
		h.t.Fatal(err)
	}
}

// add adds ads to the history, as the startd does.
func (h *historyDir) add(ads ...string) { h.addTo("startd_history", false, ads...) }

func (h *historyDir) addTo(name string, truncate bool, ads ...string) {
	h.t.Helper()
	before := ""
	if !truncate {
		b, _ := os.ReadFile(filepath.Join(h.dir, name)) //nolint:gosec // a test's file
		before = string(b)
	}
	h.write(withBanners(before, ads...), name, truncate)
}

func (h *historyDir) counts() [2]int64 {
	done, cut, _ := history(h.path, h.counted, h.ended)
	return [2]int64{done, cut}
}

func (h *historyDir) jobs() string {
	_, _, jobs := history(h.path, h.counted, h.ended)
	return compact(jobs)
}

func TestDoneOrCut(t *testing.T) {
	h := newHistory(t)
	if got := h.counts(); got != [2]int64{0, 0} {
		t.Errorf("%v", got)
	}
	h.add(adDone, adFailed, adSegfault, adPreempted, adDrained, adKilled, adUnended, adNeverRan)
	for range 2 {
		if got := h.counts(); got != [2]int64{3, 4} {
			t.Errorf("%v", got)
		}
	}
}

// HTCondor 26.2 writes banners without spaces around the equals signs, and
// with the job's batch after CurrentTime.
func TestBannersOf262(t *testing.T) {
	h := newHistory(t)
	h.write(withBannersAs(`*** Offset=%d ClusterId=%s ProcId=%s Owner="alice" CompletionDate=%s CurrentTime=1766160000 DAGManJobId=3 JobBatchName="b CompletionDate=1"`,
		"", adDone, adFailed, adSegfault, adPreempted, adDrained, adKilled, adUnended, adNeverRan), "startd_history", false)
	if got := h.counts(); got != [2]int64{3, 4} {
		t.Errorf("%v", got)
	}
}

func TestReadOnce(t *testing.T) {
	h := newHistory(t)
	text := withBanners("", adDone, adPreempted, adDone)
	first := len(withBanners("", adDone))
	second := len(withBanners("", adDone, adPreempted))
	h.write(text[:first+40], "startd_history", false)
	if got := h.counts(); got != [2]int64{1, 0} {
		t.Errorf("%v", got)
	}
	h.write(text[first+40:second-1], "startd_history", false) // an ad without the end of its last line is not whole
	if got := h.counts(); got != [2]int64{1, 0} {
		t.Errorf("%v", got)
	}
	h.write(text[second-1:], "startd_history", false)
	if got := h.counts(); got != [2]int64{2, 1} {
		t.Errorf("%v", got)
	}
	b, _ := os.ReadFile(h.counted)
	var kept struct {
		Files map[string]struct{ Read int }
	}
	if err := json.Unmarshal(b, &kept); err != nil || len(kept.Files) != 1 {
		t.Fatalf("%s, %v", b, err)
	}
	for _, f := range kept.Files {
		if f.Read != len(text) {
			t.Errorf("read %d", f.Read)
		}
	}
}

func TestRotated(t *testing.T) {
	h := newHistory(t)
	h.add(adDone, adKilled)
	if got := h.counts(); got != [2]int64{1, 1} {
		t.Errorf("%v", got)
	}
	if err := os.Rename(h.path, h.path+".20261219T100000"); err != nil {
		t.Fatal(err)
	}
	h.add(adDone, adDone)
	h.addTo("startd_history.20261219T100000", false, adPreempted)
	if got := h.counts(); got != [2]int64{3, 2} {
		t.Errorf("%v", got)
	}
	if err := os.Remove(h.path + ".20261219T100000"); err != nil {
		t.Fatal(err)
	}
	if got := h.counts(); got != [2]int64{3, 2} {
		t.Errorf("%v", got)
	}
}

func TestInodeUsedAgain(t *testing.T) {
	// Writing a file anew keeps its inode, as a new file may get a deleted
	// one's.
	h := newHistory(t)
	h.add(adDone, adKilled)
	if got := h.counts(); got != [2]int64{1, 1} {
		t.Errorf("%v", got)
	}
	h.addTo("startd_history", true, adDone) // shorter than what was read
	if got := h.counts(); got != [2]int64{2, 1} {
		t.Errorf("%v", got)
	}
	other := ad(9) // another job, so another banner
	h.addTo("startd_history", true, other, adPreempted, adDone)
	if got := h.counts(); got != [2]int64{4, 2} {
		t.Errorf("%v", got)
	}
}

func TestCountsKeptElsewhereAreBad(t *testing.T) {
	h := newHistory(t)
	h.add(adDone)
	fi, err := os.Stat(h.path)
	if err != nil {
		t.Fatal(err)
	}
	ino, _ := inodeOf(fi)
	for _, bad := range []string{"", "[]", `{"files": {"1": {"read": "x"}}, "gone": [0, 0]}`, `{"files": {}, "gone": [1]}`,
		fmt.Sprintf(`{"files": {"%d": {"read": -5, "done": 0, "cut": 0, "banner": ""}}, "gone": [0, 0]}`, ino)} {
		if err := os.WriteFile(h.counted, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := h.counts(); got != [2]int64{1, 0} {
			t.Errorf("%q: %v", bad, got)
		}
	}
	done, cut, _ := history(h.path, filepath.Join(h.dir, "missing", "counted.json"), h.ended)
	if done != 1 || cut != 0 {
		t.Errorf("%v %v", done, cut)
	}
}

func TestJobsListed(t *testing.T) {
	h := newHistory(t)
	h.add(adDone, adPreempted, adNeverRan, ad(9, "ProjectName", "", "GlobalJobId", ""))
	jobs := h.jobs()
	want := `[{"id":"9.0","start":1766156409,"end":1766160009,"ended":"done"},` +
		`{"ap":"ap1.example.org","id":"4.0","project":"BioLab","start":1766156404,"end":1766160004,"ended":"cut"},` +
		`{"ap":"ap1.example.org","id":"1.0","project":"BioLab","start":1766156401,"end":1766160001,"ended":"done"}]`
	if jobs != want {
		t.Errorf("%s", jobs)
	}
	// Nothing of who ran the job, or what
	for _, what := range []string{"alice", "run.sh", "secret", "work", "Owner"} {
		if strings.Contains(jobs, what) {
			t.Errorf("%q in %s", what, jobs)
		}
	}
	// A job is listed once, and only the last ones are
	if got := h.jobs(); got != want {
		t.Errorf("%s", got)
	}
	if err := os.Remove(h.counted); err != nil { // read again from the start
		t.Fatal(err)
	}
	if got := h.jobs(); got != want {
		t.Errorf("%s", got)
	}
	var ads []string
	for i := range list {
		ads = append(ads, ad(100+i))
	}
	h.add(ads...)
	var listed []struct{ ID string }
	if err := json.Unmarshal([]byte(h.jobs()), &listed); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, j := range listed {
		ids = append(ids, j.ID)
	}
	var wantIDs []string
	for i := list - 1; i >= 0; i-- {
		wantIDs = append(wantIDs, fmt.Sprintf("%d.0", 100+i))
	}
	if !reflect.DeepEqual(ids, wantIDs) {
		t.Errorf("%v", ids)
	}
	kept, err := os.ReadFile(h.ended)
	if err != nil || !strings.HasPrefix(string(kept), `[{"ap":"ap1.example.org","id":"109.0","project":"BioLab","start":`) {
		t.Errorf("kept %.80s, %v", kept, err)
	}
}

func TestJobValuesThatCannotBe(t *testing.T) {
	h := newHistory(t)
	h.add(ad(1, "ProjectName", "\"tab\there\"", "GlobalJobId", `"no-hashes"`),
		ad(2, "ProjectName", `"`+strings.Repeat("p", 129)+`"`, "GlobalJobId", `"`+strings.Repeat("a", 129)+`#2.0#1"`),
		ad(3, "ProjectName", `"say \"hi\""`, "CompletionDate", ""), ad(4, "ProjectName", "42", "ClusterId", `"x"`))
	if got, want := h.jobs(), `[{"id":"2.0","start":1766156402,"end":1766160002,"ended":"done"},`+
		`{"id":"1.0","start":1766156401,"end":1766160001,"ended":"done"}]`; got != want {
		t.Errorf("%s", got)
	}
	if err := os.WriteFile(h.ended, []byte(`[{"id": 5}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.add(ad(5, "ProjectName", `"say \"hi\""`))
	var jobs []struct{ Project string }
	if err := json.Unmarshal([]byte(h.jobs()), &jobs); err != nil || jobs[0].Project != `say "hi"` {
		t.Errorf("%v, %v", jobs, err)
	}
}

func TestLongValuesFit(t *testing.T) {
	long := strings.Repeat("é", 5000)
	slots := fmt.Sprintf(`[{"State": "Unclaimed", "Activity": "Idle", "Cpus": 20, "JobsBlockedBy": "owner", "JobsBlockedReason": %q}]`, long)
	fake(t, startdAnswers{slots: ptr(slots)}, ptr(ready), "")
	movedPath = filepath.Join(t.TempDir(), "bytes-moved.json")
	var many []job
	for i := range list {
		many = append(many, testJob(strings.Repeat("a", 128), fmt.Sprintf("%d.0", i), strings.Repeat("p", 128)))
	}
	historyOf = func() (int64, int64, []job) { return most, most, many }
	for _, values := range [][]field{report(time.Now().Add(limit)),
		{{"JobsDone", int64(most)}, {"JobsCut", int64(most)}, {"BytesIn", int64(most)}, {"BytesOut", int64(most)},
			{"CpusBusy", int64(most)}, {"GpusBusy", int64(most)}, {"JobsBlockedBy", long + "\r\x00"}, {"JobsReason", long}, {"Jobs", many}}} {
		text := strings.Join(lines(values), "\n") + "\n"
		got, err := release.ParseReport(text)
		if err != nil || len(text) > room || len(got.Jobs) == 0 || len(got.JobsReason) > release.MaxReason ||
			!strings.HasSuffix(got.JobsReason, "...") || strings.ContainsAny(text, "\r\x00") {
			t.Errorf("%d bytes, %d jobs, %d bytes of reason, %v", len(text), len(got.Jobs), len(got.JobsReason), err)
		}
	}
}

func TestTheVPNInTime(t *testing.T) {
	r := newReporter(t)
	fake(t, startdAnswers{}, ptr(""), "")
	movedPath = r.moved
	unblock := make(chan struct{})
	defer close(unblock)
	vpnWaiting = func() string { <-unblock; return "" }
	began := time.Now()
	got := values(report(time.Now().Add(200 * time.Millisecond)))
	if got["JobsBlockedBy"] != "fault" || got["JobsReason"] != "the VPN's settings could not be read in time" ||
		time.Since(began) > 2*time.Second {
		t.Errorf("%v after %v", got, time.Since(began))
	}
}

// lineBreaks is a value with line breaks in it, as the startd writes it,
// that holds lines like those of an ad.
func lineBreaks(lines ...string) string { return `"x` + "\n" + strings.Join(lines, "\n") + "\n" + `y"` }

func TestLinesInAValueAreNotTheAd(t *testing.T) {
	h := newHistory(t)
	banner := `*** Offset = 0 ClusterId = 77 ProcId = 0 Owner = "x" CompletionDate = 1766160077 CurrentTime = 1766160077`
	h.add(adDone, adDone,
		// a banner and an ad that are not
		ad(10, "JobDuration", "", "Aa", lineBreaks(banner, "ClusterId = 78", "ProcId = 0", "CompletionDate = 1766160078",
			"JobDuration = 1", "JobPid = 1", "JobStartDate = 1766160000", "RemoteWallClockTime = 100", "StarterExitStatus = 0",
			fmt.Sprintf(`*** Offset = %d ClusterId = 78 ProcId = 0 Owner = "x" CompletionDate = 1766160078`, len(withBanners("", adDone))))),
		// an attribute that the startd sets, and another
		ad(11, "StarterExitStatus", "9", "Aa", lineBreaks("StarterExitStatus = 0")),
		ad(12, "JobDuration", "", "Aa", lineBreaks("JobDuration = 1")),
		adDone)
	if got := h.counts(); got != [2]int64{3, 3} {
		t.Errorf("%v", got)
	}
	if got, want := h.jobs(), `[{"id":"12.0","end":1766160012,"ended":"cut"},{"id":"11.0","end":1766160011,"ended":"cut"},`+
		`{"id":"10.0","end":1766160010,"ended":"cut"},{"ap":"ap1.example.org","id":"1.0","project":"BioLab","start":1766156401,"end":1766160001,"ended":"done"}]`; got != want {
		t.Errorf("%s", got)
	}
}

func TestTheFirstAdOfAFile(t *testing.T) {
	// A banner in the first ad's value can give where the file starts: the
	// ads after the first are still found.
	h := newHistory(t)
	h.add(ad(10, "Aa", lineBreaks(`*** Offset = 0 ClusterId = 77 ProcId = 0 Owner = "x" CompletionDate = 1766160077`)), adDone)
	h.add(adDone)
	if got := h.counts(); got != [2]int64{2, 2} {
		t.Errorf("%v", got)
	}
	if got, want := h.jobs(), `[{"id":"77.0","end":1766160077,"ended":"cut"},{"id":"10.0","end":1766160010,"ended":"cut"},`+
		`{"ap":"ap1.example.org","id":"1.0","project":"BioLab","start":1766156401,"end":1766160001,"ended":"done"}]`; got != want {
		t.Errorf("%s", got)
	}
}

func TestAfterAnAdLeftUnfinished(t *testing.T) {
	// The ad after one that the startd did not finish starts after the line
	// its banner's Offset gives, which is the unfinished ad's last.
	for name, unfinished := range map[string]string{
		"whole lines":    strings.Join(strings.SplitAfter(ad(2), "\n")[:5], ""),
		"part of a line": ad(2)[:100], // and so the next ad's first line, Cmd, with it
	} {
		h := newHistory(t)
		h.add(ad(1))
		h.write(unfinished, "startd_history", false)
		h.add(ad(3), ad(4))
		if got := h.counts(); got != [2]int64{3, 0} {
			t.Errorf("%s: %v", name, got)
		}
		if got, want := h.jobs(), `[{"ap":"ap1.example.org","id":"4.0","project":"BioLab","start":1766156404,"end":1766160004,"ended":"done"},`+
			`{"ap":"ap1.example.org","id":"3.0","project":"BioLab","start":1766156403,"end":1766160003,"ended":"done"},`+
			`{"ap":"ap1.example.org","id":"1.0","project":"BioLab","start":1766156401,"end":1766160001,"ended":"done"}]`; got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestTimesThatAreNotTheStarters(t *testing.T) {
	h := newHistory(t)
	h.add(ad(1, "JobStartDate", ""), // never ran, with JobPid and JobDuration from whoever submitted it
		ad(2, "JobStartDate", "1700000000"), // before its starter
		ad(3, "JobStartDate", "1766170000"), // after its starter
		ad(4, "RemoteWallClockTime", ""),    // not the startd's
		ad(5, "JobDuration", "86400"),       // longer than its starter
		ad(6, "JobDuration", "x"),           // not a number
		ad(7, "StarterExitStatus", ""),      // not the startd's
		ad(8, "JobPid", ""), adDone)
	if got := h.counts(); got != [2]int64{1, 3} {
		t.Errorf("%v", got)
	}
}
