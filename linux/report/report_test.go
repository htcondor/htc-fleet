package report

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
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
	wasRead, wasVPN, wasCommand, wasHistory, wasMoved := readText, vpnWaiting, command, historyOf, movedPath
	t.Cleanup(func() {
		readText, vpnWaiting, command, historyOf, movedPath = wasRead, wasVPN, wasCommand, wasHistory, wasMoved
	})
	readText = func(path string) (string, bool) {
		switch path {
		case filepath.Join(htcep.Local, "detected.conf"):
			if detected == nil {
				return "", false
			}
			return *detected, true
		case "/run/address":
			return "<10.0.0.1:9618?addrs=x>\nCONDOR\n", true
		}
		return htcep.ReadText(path)
	}
	vpnWaiting = func() string { return waiting }
	command = func(_ context.Context, name string, args ...string) (string, bool) {
		if name == "condor_config_val" {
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
	historyOf = func() (*big.Int, *big.Int, []jvalue) { return big.NewInt(3), big.NewInt(1), nil }
}

// values are a report's values, with numbers as int64 and the jobs as JSON.
func values(fields []field) map[string]any {
	out := map[string]any{}
	for _, f := range fields {
		switch v := f.value.(type) {
		case *big.Int:
			out[f.name] = v.Int64()
		case []jvalue:
			out[f.name] = jvalue{kind: jarray, arr: v}.text(true)
		default:
			out[f.name] = v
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
	want := map[string]any{"JobsDone": int64(3), "JobsCut": int64(1), "Jobs": "[]", "CpusBusy": int64(6), "GpusBusy": int64(1),
		"BytesIn": int64(1572864), "BytesOut": int64(262144), "JobsBlockedBy": "", "JobsReason": ""}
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
	got := r.ready(ptr(`[{"State": "Claimed", "Activity": "Busy", "Cpus": Infinity, "GPUs": NaN, "JobsBlockedBy": ""}]`),
		ptr(`[{"TotalTransferInputMB": Infinity, "TotalTransferOutputMB": 1e300}]`))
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
	if want := `{"start": 200, "in": 1048576, "out": 524288, "before_in": 8388608, "before_out": 1572864}`; err != nil || string(b) != want {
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
	want := map[string]any{"JobsDone": int64(3), "JobsCut": int64(1), "Jobs": "[]", "BytesIn": int64(0), "BytesOut": int64(0),
		"JobsBlockedBy": "vpn", "JobsReason": "waiting for the VPN: the VPN's broker or its Docker driver is not running"}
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
	got := lines([]field{{"CpusBusy", big.NewInt(2)}, {"JobsBlockedBy", "owner"}, {"JobsReason", "a \"b\"\nc"}})
	if want := []string{"CpusBusy = 2", `JobsBlockedBy = "owner"`, `JobsReason = "a 'b' c"`}; !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
}

func testJob(ap, id, project string) jvalue {
	j := jObject()
	j.set("ap", jString(ap))
	j.set("id", jString(id))
	j.set("project", jString(project))
	j.set("start", jInt(1766156400))
	j.set("end", jInt(1766160000))
	j.set("ended", jString("done"))
	return j
}

func TestJobsPrinted(t *testing.T) {
	job := testJob("ap1.example.org", "12.0", `Bio "Lab"`)
	got := lines([]field{{"JobsDone", big.NewInt(1)}, {"Jobs", []jvalue{job}}, {"JobsReason", "x"}})
	want := []string{"JobsDone = 1", `JobsReason = "x"`,
		`Jobs = [{"ap":"ap1.example.org","id":"12.0","project":"Bio \"Lab\"","start":1766156400,"end":1766160000,"ended":"done"}]`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
	if got := lines([]field{{"JobsDone", big.NewInt(0)}, {"Jobs", []jvalue{}}}); !reflect.DeepEqual(got, []string{"JobsDone = 0"}) {
		t.Errorf("%q", got)
	}
	// The report stays short enough for htc-zygote: the oldest jobs are left
	// out.
	var many []jvalue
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
		if string(j) != many[i].text(true) {
			t.Errorf("job %d: %s", i, j)
		}
	}
}

// ad is a job's ad as the startd writes it to its history, here one that ran
// and ended on its own. A change of "" leaves the attribute out.
func ad(cluster int, changes ...string) string {
	attrs := map[string]string{"BadputCausedByDraining": "false", "BadputCausedByPreemption": "false", "ClusterId": fmt.Sprint(cluster),
		"CompletionDate": fmt.Sprint(1766160000 + cluster), "Cmd": `"/home/alice/run.sh"`, "Arguments": `"--secret x"`,
		"ExitBySignal": "false", "ExitCode": "0", "GlobalJobId": fmt.Sprintf(`"ap1.example.org#%d.0#1766150000"`, cluster),
		"Iwd": `"/home/alice/work"`, "JobDuration": "61.5", "JobPid": "4242", "JobStatus": "4", "Owner": `"alice"`, "ProcId": "0",
		"ProjectName": `"BioLab"`, "RemoteWallClockTime": "3600", "StarterExitStatus": "0", "User": `"alice@example.org"`}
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
		return names[i] < names[j]
	})
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%s = %s\n", name, attrs[name])
	}
	fmt.Fprintf(&b, "*** Offset = 0 ClusterId = %d ProcId = 0 Owner = \"alice\" CompletionDate = 1766160000 CurrentTime = 1766160000\n", cluster)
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
	adNeverRan  = ad(8, "JobPid", "", "JobDuration", "", "ExitCode", "", "JobStatus", "3")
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

func (h *historyDir) add(text string) { h.write(text, "startd_history", false) }

func (h *historyDir) counts() [2]int64 {
	done, cut, _ := history(h.path, h.counted, h.ended)
	return [2]int64{done.Int64(), cut.Int64()}
}

func (h *historyDir) jobs() string {
	_, _, jobs := history(h.path, h.counted, h.ended)
	return jvalue{kind: jarray, arr: jobs}.text(true)
}

func TestDoneOrCut(t *testing.T) {
	h := newHistory(t)
	if got := h.counts(); got != [2]int64{0, 0} {
		t.Errorf("%v", got)
	}
	h.add(adDone + adFailed + adSegfault + adPreempted + adDrained + adKilled + adUnended + adNeverRan)
	for range 2 {
		if got := h.counts(); got != [2]int64{3, 4} {
			t.Errorf("%v", got)
		}
	}
}

func TestReadOnce(t *testing.T) {
	h := newHistory(t)
	h.add(adDone + adPreempted[:40])
	if got := h.counts(); got != [2]int64{1, 0} {
		t.Errorf("%v", got)
	}
	h.add(adPreempted[40 : len(adPreempted)-1]) // an ad without the end of its last line is not whole
	if got := h.counts(); got != [2]int64{1, 0} {
		t.Errorf("%v", got)
	}
	h.add("\n" + adDone)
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
		if f.Read != len(adDone+adPreempted+adDone) {
			t.Errorf("read %d", f.Read)
		}
	}
}

func TestRotated(t *testing.T) {
	h := newHistory(t)
	h.add(adDone + adKilled)
	if got := h.counts(); got != [2]int64{1, 1} {
		t.Errorf("%v", got)
	}
	if err := os.Rename(h.path, h.path+".20261219T100000"); err != nil {
		t.Fatal(err)
	}
	h.add(adDone + adDone)
	h.write(adPreempted, "startd_history.20261219T100000", false)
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
	h.add(adDone + adKilled)
	if got := h.counts(); got != [2]int64{1, 1} {
		t.Errorf("%v", got)
	}
	h.write(adDone, "startd_history", true) // shorter than what was read
	if got := h.counts(); got != [2]int64{2, 1} {
		t.Errorf("%v", got)
	}
	other := ad(9) // the same at the start but for the job's ID in the banner
	h.write(other+adPreempted+adDone, "startd_history", true)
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
	if done.Int64() != 1 || cut.Int64() != 0 {
		t.Errorf("%v %v", done, cut)
	}
}

func TestJobsListed(t *testing.T) {
	h := newHistory(t)
	h.add(adDone + adPreempted + adNeverRan + ad(9, "ProjectName", "", "GlobalJobId", "", "RemoteWallClockTime", ""))
	jobs := h.jobs()
	want := `[{"id":"9.0","end":1766160009,"ended":"done"},` +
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
	var b strings.Builder
	for i := range list {
		b.WriteString(ad(100 + i))
	}
	h.add(b.String())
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
	if err != nil || !strings.HasPrefix(string(kept), `[{"ap": "ap1.example.org", "id": "109.0", "project": "BioLab", "start": `) {
		t.Errorf("kept %.80s, %v", kept, err)
	}
}

func TestJobValuesThatCannotBe(t *testing.T) {
	h := newHistory(t)
	h.add(ad(1, "ProjectName", "\"tab\there\"", "GlobalJobId", `"no-hashes"`, "RemoteWallClockTime", "9e99") +
		ad(2, "ProjectName", `"`+strings.Repeat("p", 129)+`"`, "GlobalJobId", `"`+strings.Repeat("a", 129)+`#2.0#1"`, "RemoteWallClockTime", "-5") +
		ad(3, "ProjectName", `"say \"hi\""`, "CompletionDate", "") + ad(4, "ProjectName", "42", "ClusterId", `"x"`))
	if got, want := h.jobs(), `[{"id":"2.0","end":1766160002,"ended":"done"},{"id":"1.0","end":1766160001,"ended":"done"}]`; got != want {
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

func TestJSON(t *testing.T) {
	for in, want := range map[string]string{
		`{"b": 1, "a": [1.50, -0, 1E2, "\u00e9\ud83d\ude00", null, true]}`: `{"b": 1, "a": [1.5, 0, 100.0, "\u00e9\ud83d\ude00", null, true]}`,
		`{"a": 1, "b": 2, "a": 3}`:     `{"a": 3, "b": 2}`,
		` [NaN, Infinity, -Infinity] `: `[NaN, Infinity, -Infinity]`,
		`"<&>\u007f"`:                  `"<&>\u007f"`,
	} {
		v, err := parseJSON(in, false)
		if err != nil || v.text(false) != want {
			t.Errorf("%s: %s, %v", in, v.text(false), err)
		}
	}
	for _, bad := range []string{"", "01", "[1,]", "{\"a\" 1}", "1.", "-", "\"\t\"", "[1] x", "\ufeff[]"} {
		if _, err := parseJSON(bad, false); err == nil {
			t.Errorf("%q read", bad)
		}
	}
	if v, err := parseJSON("[NaN]", true); err != nil || v.text(true) != "[null]" {
		t.Errorf("%s, %v", v.text(true), err)
	}
}
