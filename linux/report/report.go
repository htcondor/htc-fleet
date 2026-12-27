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
// starter failed, or if it had not ended when its starter did. A job that
// ended on its own is done, whatever its exit status. One that never ran
// counts as neither. Jobs lists the last of them, newest first, as JSON: each
// one's access point, ID and project, when it started and ended, and whether
// it was done or cut; nothing of who ran it or what it ran.
//
// JobsBlockedBy and JobsReason say why no job may start: what owner-probe
// says, of the categories that decide the machine's state; that owner-probe
// has yet to run; or that the startd has yet to start or does not answer.
package report

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

var (
	slotAttrs   = []string{"State", "Activity", "Cpus", "GPUs", "JobsBlockedBy", "JobsBlockedReason"}
	daemonAttrs = []string{"DaemonStartTime", "TotalTransferInputMB", "TotalTransferOutputMB"}
)

// most is more of anything than a report may say; past it a value is
// unknown.
const most = 1 << 53

var mostInt = big.NewInt(most)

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
	readText   = htcep.ReadText
	vpnWaiting = htcep.VPNWaiting
	// command is the output of a command that is killed at ctx's end, and
	// whether it succeeded.
	command = func(ctx context.Context, name string, args ...string) (string, bool) {
		cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // HTCondor's tools
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		return string(out), err == nil
	}
	historyOf = func() (done, cut *big.Int, jobs []jvalue) { return history(historyPath, countedPath, endedPath) }
)

// Main prints the report.
func Main([]string) int {
	for _, line := range lines(report(time.Now().Add(limit))) {
		fmt.Println(line)
	}
	return 0
}

// field is a line of the report: its name, and a value that is a *big.Int,
// a string, or the jobs as a []jvalue.
type field struct {
	name  string
	value any
}

// timeout is the context for a command, which ends in time for the report to
// end by deadline.
func timeout(deadline time.Time) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), left(deadline))
}

// left is how long a command may take, for the report to end by deadline.
func left(deadline time.Time) time.Duration { return max(100*time.Millisecond, time.Until(deadline)) }

// startd is the startd's own address, or "".
func startd(deadline time.Time) string {
	ctx, cancel := timeout(deadline)
	defer cancel()
	out, ok := command(ctx, "condor_config_val", "STARTD_ADDRESS_FILE")
	if !ok {
		return ""
	}
	path := strings.TrimSpace(out)
	if path == "" {
		return ""
	}
	t, _ := readText(path)
	lines := htcep.SplitLines(t)
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "<") {
		return ""
	}
	return lines[0]
}

// query is the ads that the startd answers with, and whether it answers.
func query(deadline time.Time, address string, attrs []string, daemon bool) ([]jvalue, bool) {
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
	if !utf8.ValidString(out) {
		return nil, false
	}
	if strings.TrimSpace(out) == "" {
		return nil, true
	}
	ads, err := parseJSON(out, true)
	if err != nil || ads.kind != jarray {
		return nil, false
	}
	return ads.arr, true
}

// whole is a count from an ad, or 0.
func whole(v jvalue) *big.Int {
	switch v.kind {
	case jbool:
		if v.b {
			return big.NewInt(1)
		}
	case jint:
		if v.i.Sign() > 0 && v.i.Cmp(mostInt) < 0 {
			return new(big.Int).Set(v.i)
		}
	case jfloat:
		if v.f > 0 && v.f < most {
			return big.NewInt(int64(v.f))
		}
	}
	return new(big.Int)
}

// megabytes is the bytes of a number of MB in an ad, or nil.
func megabytes(v jvalue) *big.Int {
	switch v.kind {
	case jint:
		if v.i.Sign() >= 0 && v.i.Cmp(big.NewInt(most>>20)) < 0 {
			return new(big.Int).Lsh(v.i, 20)
		}
	case jfloat:
		if v.f >= 0 && v.f < most>>20 {
			return big.NewInt(int64(math.RoundToEven(v.f * (1 << 20))))
		}
	}
	return nil
}

// field of an ad, or null.
func attr(ad jvalue, name string) jvalue {
	v, _ := ad.get(name)
	return v
}

// measure is what jobs have, and why none may start, from the startd's slot
// ads.
func measure(slots []jvalue) []field {
	cpus, gpus := new(big.Int), new(big.Int)
	var blocked *jvalue
	for i, ad := range slots {
		if s, a := attr(ad, "State"), attr(ad, "Activity"); s.kind == jstring && s.s == "Claimed" &&
			a.kind == jstring && (a.s == "Busy" || a.s == "Retiring") {
			cpus = least(cpus.Add(cpus, whole(attr(ad, "Cpus"))))
			gpus = least(gpus.Add(gpus, whole(attr(ad, "GPUs"))))
		}
		if blocked == nil && attr(ad, "JobsBlockedBy").kind == jstring {
			blocked = &slots[i]
		}
	}
	out := []field{{"CpusBusy", cpus}, {"GpusBusy", gpus}}
	switch {
	case len(slots) == 0:
		return append(out, field{"JobsBlockedBy", "fault"}, field{"JobsReason", "the startd has no slots"})
	case blocked == nil:
		return append(out, field{"JobsBlockedBy", "starting"}, field{"JobsReason", "the machine has yet to see whether jobs may start"})
	}
	var reasons []htcep.Reason
	for c := range strings.SplitSeq(attr(*blocked, "JobsBlockedBy").s, ",") {
		if c = pyStrip(c); c != "" {
			reasons = append(reasons, htcep.Reason{Category: c})
		}
	}
	var categories []string
	for _, r := range htcep.FirstBlocked(reasons) {
		if !contains(categories, r.Category) {
			categories = append(categories, r.Category)
		}
	}
	why := ""
	if w := attr(*blocked, "JobsBlockedReason"); w.kind == jstring && len(categories) > 0 {
		why = w.s
	}
	return append(out, field{"JobsBlockedBy", strings.Join(categories, ", ")}, field{"JobsReason", why})
}

func contains(s []string, x string) bool {
	for _, v := range s {
		if v == x {
			return true
		}
	}
	return false
}

// pyStrip removes white space at both ends, as Unicode has it, with the
// separators \x1c to \x1f.
func pyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r >= '\x1c' && r <= '\x1f' })
}

// least is n, or most if that is less.
func least(n *big.Int) *big.Int {
	if n.Cmp(mostInt) > 0 {
		return new(big.Int).Set(mostInt)
	}
	return n
}

// movedKeys are what bytes-moved.json holds.
var movedKeys = []string{"start", "in", "out", "before_in", "before_out"}

// moved is the bytes moved into and out of jobs since the container started,
// from the startd's own ad, or none if it did not answer. The startd counts
// from zero each time it starts.
func moved(path string, daemon []jvalue) (in, out *big.Int) {
	was := readMoved(path)
	ad := jObject()
	if len(daemon) > 0 && daemon[0].isObject() {
		ad = daemon[0]
	}
	start := attr(ad, "DaemonStartTime")
	nowIn, nowOut := megabytes(attr(ad, "TotalTransferInputMB")), megabytes(attr(ad, "TotalTransferOutputMB"))
	n := func(k string) *big.Int { v, _ := was.get(k); return v.i }
	if nowIn != nil && nowOut != nil {
		if start.kind != jint {
			start, _ = was.get("start")
		}
		if start.i.Cmp(n("start")) != 0 || nowIn.Cmp(n("in")) < 0 || nowOut.Cmp(n("out")) < 0 { // the startd started again
			was.set("before_in", jvalue{kind: jint, i: new(big.Int).Add(n("before_in"), n("in"))})
			was.set("before_out", jvalue{kind: jint, i: new(big.Int).Add(n("before_out"), n("out"))})
		}
		was.set("start", start)
		was.set("in", jvalue{kind: jint, i: nowIn})
		was.set("out", jvalue{kind: jint, i: nowOut})
		replace(path, was.text(false))
	}
	return least(new(big.Int).Add(n("before_in"), n("in"))), least(new(big.Int).Add(n("before_out"), n("out")))
}

// readMoved is what bytes-moved.json holds, or zeros if it holds nothing that
// this program writes.
func readMoved(path string) jvalue {
	if t, ok := readText(path); ok {
		if was, err := parseJSON(t, false); err == nil && was.isObject() {
			good := true
			for _, k := range movedKeys {
				if v, ok := was.get(k); !ok || v.kind != jint {
					good = false
				}
			}
			if good {
				return was
			}
		}
	}
	was := jObject()
	for _, k := range movedKeys {
		was.set(k, jInt(0))
	}
	return was
}

// replace writes a file whole, through a file of its own that it renames.
// What cannot be written is not.
func replace(path, data string) {
	temp := fmt.Sprintf("%s.%d", path, os.Getpid())
	if os.WriteFile(temp, []byte(data), 0o666) != nil { //nolint:gosec // as the umask allows
		return
	}
	if os.Rename(temp, path) != nil {
		_ = os.Remove(temp)
	}
}

// report is the values of the report, from wherever they are known.
func report(deadline time.Time) []field {
	done, cut, jobs := historyOf()
	out := []field{{"JobsDone", done}, {"JobsCut", cut}, {"Jobs", jobs}}
	bytes := func(daemon []jvalue) {
		in, o := moved(movedPath, daemon)
		out = append(out, field{"BytesIn", in}, field{"BytesOut", o})
	}
	if detected, _ := readText(filepath.Join(htcep.Local, "detected.conf")); !strings.Contains(detected, "ReadyDaemons") {
		bytes(nil)
		if waiting := vpnWaiting(); waiting != "" {
			return append(out, field{"JobsBlockedBy", "vpn"}, field{"JobsReason", "waiting for the VPN: " + waiting})
		}
		return append(out, field{"JobsBlockedBy", "selftest"}, field{"JobsReason", "the machine has not passed its self-test"})
	}
	address := startd(deadline)
	var slots []jvalue
	ok := false
	if address != "" {
		slots, ok = query(deadline, address, slotAttrs, false)
	}
	if !ok {
		bytes(nil)
		return append(out, field{"JobsBlockedBy", "fault"}, field{"JobsReason", "the startd does not answer"})
	}
	daemon, _ := query(deadline, address, daemonAttrs, true)
	bytes(daemon)
	return append(out, measure(slots)...)
}

// lines are the lines of the report, with as many of the jobs as fit in
// room.
func lines(values []field) []string {
	var out []string
	var jobs []jvalue
	for _, f := range values {
		switch v := f.value.(type) {
		case []jvalue:
			jobs = v
		case string:
			out = append(out, fmt.Sprintf(`%s = "%s"`, f.name, strings.ReplaceAll(strings.ReplaceAll(v, `"`, "'"), "\n", " ")))
		default:
			out = append(out, fmt.Sprintf("%s = %v", f.name, v))
		}
	}
	space := room
	for _, line := range out {
		space -= len(line) + 1
	}
	for n := len(jobs); n > 0; n-- {
		line := "Jobs = " + jvalue{kind: jarray, arr: jobs[:n]}.text(true)
		if len(line)+1 <= space {
			out = append(out, line)
			break
		}
	}
	return out
}
