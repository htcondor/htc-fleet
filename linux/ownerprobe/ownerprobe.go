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

// Package ownerprobe decides whether jobs may run here now. The startd runs
// it every few seconds and acts on JobsMayStart, JobsMustLeave, JobsMustDie
// and OwnerBack. JobsReason says why, in the machine's ad and, whenever the
// answer changes, in the log. JobsBlockedBy says the same as categories:
// owner, unseen, memory, disk, load, metered, schedule, fault, vpn and
// draining. JobsBlockedReason says why for the categories that decide the
// machine's state for htc-zygote: a problem first, then draining, then the
// lending hours, then the owner.
//
// SIFDiskFull says that the disk is too full for a .sif image that a job
// could not convert in the last few minutes, and LeavingJobs the
// GlobalJobIds of the jobs whose containers the docker wrapper waits to
// create until the startd evicts them: the policy starts no .sif job while
// the disk is full, and kills the starters of those jobs at once.
//
// JobsDecidedAt says when, so that the policy can count an answer that is
// not renewed as none. A report that is missing or old makes its values
// unknown, which counts as the owner being here. A network that is not known
// to be metered counts as not metered.
//
// In WSL, where HTC_EP_SHARE_GPU shares the GPU that Windows lends,
// GpuJobsMayStart and GpuJobsMustLeave say the same for jobs with the GPU
// alone, from Windows' report of the owner's use of it, and GpuJobsReason
// why. What cannot be seen counts as the owner using it.
package ownerprobe

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/linux/dockerwrap"

	"github.com/htcondor/htc-fleet/internal/lending"
	"github.com/htcondor/htc-fleet/linux/htcep"
)

// fromWatch are the values that the watcher reports, in the order of the
// probe's output.
var fromWatch = []string{"OwnerPaused", "OwnerIdleSeconds", "OwnerGpuProcs", "OwnerLoad", "HostMemAvailableMb",
	"OwnerOnBattery", "NetworkMetered", "HostUtcOffset", "OwnerGPUIdleSeconds", "GPUMeasurementOK", "OwnerFullScreen"}

// limitNames are what STARTD_CRON_OWNER_ENV gives, with LENDING_HOURS, which
// may be missing or empty, and CACHE_DISK_MB.
var limitNames = []string{"IDLE_SECONDS", "OWNER_DISK_MB", "START_FREE_MB", "EVICT_FREE_MB", "HURRY_FREE_MB"}

// busy is the OwnerLoad above which no job starts.
const busy = 2.0

var days = [7]string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

// Main writes the probe's values for the startd, and logs the answer when it
// changes. The startd keeps the last answer it read until another comes, so
// whatever stops the probe from deciding is an answer too: jobs must leave.
func Main([]string) (code int) {
	now := float64(time.Now().UnixNano()) / 1e9
	answered := false
	fail := func(why string) int {
		fmt.Fprintf(os.Stderr, "owner-probe: %s\n", why)
		if !answered {
			fmt.Print(failed(why, now))
		}
		return 1
	}
	defer func() {
		if r := recover(); r != nil {
			code = fail(fmt.Sprint(r))
		}
	}()
	text, ok := htcep.Read(filepath.Join(htcep.Shared, "owner"))
	disk, err := diskFree()
	if err != nil {
		return fail(err.Error())
	}
	_, err = os.Stat(filepath.Join(htcep.Local, "draining"))
	vpn, _ := htcep.Read(filepath.Join(htcep.Local, "vpn"))
	broken, _ := htcep.Read(htcep.GPUBroken)
	var room sifRoom
	if free, err := freeMB(htcep.Execute); err == nil {
		room.full, room.jobs = dockerwrap.Leaving(free<<20, time.Now())
	}
	in := inputs{
		gpu:      htcep.WSLGPU() && htcep.GPUShared(),
		broken:   strings.TrimSpace(broken),
		seen:     seenByWatch(text, ok && htcep.Fresh(text, 30)),
		disk:     disk,
		room:     room,
		draining: err == nil,
		env:      environ(),
		fault: func(network string) string {
			why, known := dockerwrap.MachineFault(network)
			return steadyFault(faultState, why, known, now)
		},
		vpn: vpn,
		now: now,
	}
	out, d, err := answer(in)
	if err != nil {
		return fail(err.Error())
	}
	fmt.Print(out)
	answered = true
	logged := htcep.Tail(filepath.Join(htcep.Logs, "PolicyLog"), 4*mostText)
	if line := logLine(logged, d); line != "" {
		htcep.Log("PolicyLog", line)
	}
	return 0
}

// failed is what the startd reads when the probe cannot decide.
func failed(why string, now float64) string {
	why = classAdString("the owner probe cannot decide: " + why)
	return fmt.Sprintf("JobsMayStart = False\nJobsMustLeave = True\nOwnerBack = False\nJobsMustDie = False\n"+
		"JobsReason = \"%s\"\nJobsBlockedBy = \"fault\"\nJobsBlockedReason = \"%s\"\nJobsDecidedAt = %d\n-\n",
		why, why, decidedAt(now))
}

// decidedAt is when the probe decided, in whole seconds since 1970, for
// JobsDecidedAt: the policy counts an answer older than 30 s as none.
func decidedAt(now float64) int64 {
	if math.IsNaN(now) || math.IsInf(now, 0) {
		return 0
	}
	return int64(math.Floor(now))
}

// sifRoom is whether the disk is too full for .sif images, and the
// GlobalJobIds of the jobs that wait to leave.
type sifRoom struct {
	full bool
	jobs []string
}

// inputs are what the probe decides from.
type inputs struct {
	seen     map[string]value
	disk     int64
	room     sifRoom
	draining bool
	env      map[string]string           // the limits, from STARTD_CRON_OWNER_ENV, and JOB_NETWORK
	fault    func(network string) string // why no job may start at the moment
	vpn      string                      // the VPN's report
	now      float64
	gpu      bool   // in WSL: whether the GPU that Windows lends is shared
	broken   string // why the self-test dropped that GPU, or ""
}

// answer is what the startd reads: the watcher's values, the answer and why,
// and a line of "-". The error says that something given cannot be read at
// all.
func answer(in inputs) (string, decision, error) {
	network := in.env["JOB_NETWORK"]
	fault := "this machine is not configured"
	if _, ok := htcep.Networks[network]; ok {
		fault = in.fault(network)
	}
	connected := network != "vpn" || strings.Contains(in.vpn, "\nConnected = True\n")
	d, err := decide(in.seen, in.disk, fault, in.draining, in.env, connected, in.now)
	if err != nil {
		return "", d, err
	}
	leave, wait, err := reasons(in.seen, in.disk, fault, in.draining, in.env, connected, in.now)
	if err != nil {
		return "", d, err
	}
	out := output(in.seen, in.disk, in.room, d, leave, wait, in.now)
	if in.gpu {
		gpuStart, gpuLeave, gpuWhy := gpuJobs(in.seen, in.env, in.broken)
		out += fmt.Sprintf("GpuJobsMayStart = %s\nGpuJobsMustLeave = %s\nGpuJobsReason = \"%s\"\n",
			title(gpuStart), title(gpuLeave), classAdString(gpuWhy))
	}
	return out + "-\n", d, nil
}

// gpuJobs is, for the GPU that Windows lends, whether a job with it may
// start, whether one must leave, and why. A job starts once the owner has
// left the GPU alone for IDLE_SECONDS with nothing full screen, and leaves
// within a minute of the owner using it. The owner's use of it that cannot
// be seen counts as use. broken: why the self-test dropped the GPU.
func gpuJobs(seen map[string]value, limits map[string]string, broken string) (start, leave bool, why string) {
	if broken != "" {
		return false, true, broken
	}
	wait, err := strconv.ParseInt(limits["IDLE_SECONDS"], 10, 64)
	if err != nil {
		return false, true, "this machine is not configured"
	}
	idle, full, measured := seen["OwnerGPUIdleSeconds"], seen["OwnerFullScreen"], seen["GPUMeasurementOK"]
	if measured != boolValue(true) || !idle.defined() || !full.defined() {
		why := "the owner's use of the GPU cannot be seen"
		if reason := seen["GPUMeasurementReason"]; measured == boolValue(false) && reason.defined() {
			why += ": " + reason.text
		}
		return false, true, why
	}
	switch {
	case idle.less(60):
		return false, true, fmt.Sprintf("the owner used the GPU %s s ago", idle)
	case full.truth():
		return false, false, "a program is full screen on Windows"
	case idle.less(wait):
		return false, false, fmt.Sprintf("the owner used the GPU %d min ago", idle.minutes())
	}
	return true, false, fmt.Sprintf("the owner has not used the GPU for %d min", idle.minutes())
}

// logLine is what the policy log is to say of a decision, or "" if its last
// line says it already. The log may be given from anywhere before its last
// line.
func logLine(log string, d decision) string {
	state := d.state()
	lines := htcep.SplitLines(log)
	if len(lines) > 0 && strings.Contains(lines[len(lines)-1], " "+state+": ") {
		return ""
	}
	return state + ": " + classAdString(d.why)
}

// environ is the environment, by name.
func environ() map[string]string {
	out := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

// output is what the startd reads: the watcher's values, and the answer and
// why and when.
func output(seen map[string]value, disk int64, room sifRoom, d decision, leave, wait []htcep.Reason, now float64) string {
	var b strings.Builder
	for _, name := range fromWatch {
		fmt.Fprintf(&b, "%s = %s\n", name, seen[name])
	}
	var texts []string
	for _, r := range htcep.FirstBlocked(append(append([]htcep.Reason{}, leave...), wait...)) {
		texts = append(texts, r.Text)
	}
	fmt.Fprintf(&b, "HostDiskFreeMb = %d\nSIFDiskFull = %s\nLeavingJobs = \"%s\"\n", disk, title(room.full),
		classAdString(joinWithin(room.jobs, mostText)))
	fmt.Fprintf(&b, "JobsMayStart = %s\nJobsMustLeave = %s\nOwnerBack = %s\n"+
		"JobsMustDie = %s\nJobsReason = \"%s\"\nJobsBlockedBy = \"%s\"\nJobsBlockedReason = \"%s\"\nJobsDecidedAt = %d\n",
		title(d.mayStart), title(d.mustLeave), title(ownerBack(leave)), title(d.mustDie), classAdString(d.why),
		classAdString(strings.Join(blockedBy(leave, wait), ", ")), classAdString(strings.Join(texts, "; ")), decidedAt(now))
	return b.String()
}

// mostText is the most bytes of text in one of the probe's strings.
const mostText = 1000

// joinWithin is words with spaces between, as many whole words as fit in
// most bytes.
func joinWithin(words []string, most int) string {
	var b strings.Builder
	for _, w := range words {
		sep := min(b.Len(), 1)
		if b.Len()+sep+len(w) > most {
			break
		}
		if sep > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(w)
	}
	return b.String()
}

// classAdString is text that can go between the quotes of a ClassAd string,
// in the old syntax that the startd reads its cron jobs' output in as well as
// the new: double quotes become single ones, backslashes slashes, and
// control characters spaces. It is cut to mostText bytes.
func classAdString(text string) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case r == '"':
			return '\''
		case r == '\\':
			return '/'
		case r < ' ' || r == 0x7f:
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, "?"))
	if len(text) <= mostText {
		return text
	}
	cut := mostText - len("...")
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "..."
}

// title is True or False.
func title(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

// diskFree is diskFreeMB, or another in a test.
var diskFree = diskFreeMB

// diskFreeMB is the free space where sandboxes are, or where Docker keeps
// containers, whichever is less.
func diskFreeMB() (int64, error) {
	least := int64(math.MaxInt64)
	for _, path := range []string{htcep.Execute, "/"} {
		free, err := freeMB(path)
		if err != nil {
			return 0, err
		}
		least = min(least, free)
	}
	return least, nil
}

var (
	wholeText   = regexp.MustCompile(`^-?[0-9]+$`)
	decimalText = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
)

// seenByWatch is what the watcher reports, with undefined for what is not
// known. A report that is not fresh says nothing. GPUMeasurementReason and
// OwnerUnseenReason, text, are apart: they go into GpuJobsReason, and into
// JobsReason when OwnerIdleSeconds is undefined.
func seenByWatch(text string, fresh bool) map[string]value {
	lines := map[string]string{}
	if fresh {
		for _, line := range htcep.SplitLines(text) {
			if name, v, ok := strings.Cut(line, " = "); ok {
				lines[name] = v
			}
		}
	}
	out := map[string]value{}
	for _, name := range fromWatch {
		text := lines[name]
		switch {
		case text == "True" || text == "False":
			out[name] = boolValue(text == "True")
		case wholeText.MatchString(text):
			if n, err := strconv.ParseInt(text, 10, 64); err == nil {
				out[name] = wholeValue(n)
			}
		case decimalText.MatchString(text):
			f, _ := strconv.ParseFloat(text, 64)
			out[name] = decimalValue(f)
		}
	}
	for _, name := range []string{"GPUMeasurementReason", "OwnerUnseenReason"} {
		if reason := strings.TrimSpace(lines[name]); reason != "" && reason != "undefined" {
			out[name] = value{text: reason}
		}
	}
	return out
}

// outsideHours is why jobs must leave for HTC_EP_LENDING_HOURS, or nil.
// offset is the machine's time zone, in seconds east of UTC; now is in
// seconds since 1970.
func outsideHours(text string, offset value, now float64) *htcep.Reason {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	week, err := lending.Parse(text)
	if err != nil {
		return &htcep.Reason{Category: "fault", Text: "HTC_EP_LENDING_HOURS cannot be read: " + err.Error()}
	}
	if !offset.defined() {
		return &htcep.Reason{Category: "unseen", Text: "the machine's local time cannot be seen"}
	}
	local := now + offset.f
	if math.IsNaN(local) || math.Abs(local) > 1e15 {
		return &htcep.Reason{Category: "unseen", Text: "the machine's local time cannot be seen"}
	}
	minute := minuteOfWeek(local)
	if week[minute] {
		return nil
	}
	for m := minute + 1; m < minute+lending.Week; m++ {
		if later := m % lending.Week; week[later] {
			return &htcep.Reason{Category: "schedule", Text: fmt.Sprintf("outside the hours this machine is lent, until %s %02d:%02d",
				days[later/lending.Day], later%lending.Day/60, later%60)}
		}
	}
	return &htcep.Reason{Category: "schedule", Text: "this machine is never lent"}
}

// minuteOfWeek is the minute of the week, from Monday 00:00, of a local time
// in seconds since 1970.
func minuteOfWeek(local float64) int {
	t := time.Unix(int64(math.Floor(local)), 0).UTC()
	return (int(t.Weekday())+6)%7*lending.Day + t.Hour()*60 + t.Minute()
}

// limitsOf are the limits, by name, or false if one is missing or not a
// whole number.
func limitsOf(limits map[string]string) (map[string]int64, bool) {
	out := map[string]int64{}
	for _, name := range limitNames {
		text, ok := limits[name]
		if !ok {
			return nil, false
		}
		n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err != nil {
			return nil, false
		}
		out[name] = n
	}
	return out, true
}

var errNotConfigured = errors.New("this machine is not configured")

// reasons are why jobs must leave, and why no job may start. The error says
// that something given cannot be read at all.
func reasons(seen map[string]value, disk int64, fault string, draining bool, limits map[string]string, connected bool,
	now float64) (leave, wait []htcep.Reason, err error) {
	idle, gpu, load := seen["OwnerIdleSeconds"], seen["OwnerGpuProcs"], seen["OwnerLoad"]
	memory := seen["HostMemAvailableMb"]
	limit, ok := limitsOf(limits)
	if !ok {
		return []htcep.Reason{{Category: "fault", Text: errNotConfigured.Error()}}, nil, nil
	}
	// The startd reserves what the Pelican cache may still take, which jobs
	// need not leave for.
	var unfilled int64
	if text := limits["CACHE_DISK_MB"]; text != "" {
		if unfilled, err = strconv.ParseInt(strings.TrimSpace(text), 10, 64); err != nil {
			return nil, nil, fmt.Errorf("CACHE_DISK_MB %q is not a whole number", text)
		}
	}
	add := func(to *[]htcep.Reason, category, text string) {
		*to = append(*to, htcep.Reason{Category: category, Text: text})
	}

	if !seen["OwnerPaused"].defined() || !idle.defined() || !gpu.defined() {
		why := "the owner's activity cannot be seen"
		if reason := seen["OwnerUnseenReason"]; reason.defined() && !idle.defined() {
			why += ": " + reason.text
		}
		add(&leave, "unseen", why)
	}
	if seen["OwnerPaused"].truth() {
		add(&leave, "owner", "jobs are paused")
	}
	if seen["OwnerOnBattery"].truth() {
		add(&leave, "owner", "the PC runs on its battery")
	}
	if hours := outsideHours(limits["LENDING_HOURS"], seen["HostUtcOffset"], now); hours != nil {
		leave = append(leave, *hours)
	}
	if idle.defined() && idle.less(60) {
		add(&leave, "owner", fmt.Sprintf("the owner was active %s s ago", idle))
	} else if idle.defined() && idle.atMost(limit["IDLE_SECONDS"]) {
		add(&wait, "owner", fmt.Sprintf("the owner was active %d min ago", idle.minutes()))
	}
	if gpu.truth() {
		add(&leave, "owner", fmt.Sprintf("the owner has %s processes on the GPU", gpu))
	}
	if fault != "" {
		add(&leave, "fault", fault)
	}
	if disk <= limit["OWNER_DISK_MB"]-unfilled {
		add(&leave, "disk", fmt.Sprintf("only %d MB of disk are free", disk))
	}

	// Jobs that must die must leave too, whichever limit is the lower.
	switch {
	case !memory.defined():
		add(&wait, "unseen", "free memory is unknown")
	case memory.less(max(limit["EVICT_FREE_MB"], limit["HURRY_FREE_MB"])):
		add(&leave, "memory", fmt.Sprintf("only %s MB of memory are free", memory))
	case memory.atMost(limit["START_FREE_MB"]):
		add(&wait, "memory", fmt.Sprintf("only %s MB of memory are free", memory))
	}
	switch {
	case !load.defined():
		add(&wait, "unseen", "the owner's load is unknown")
	case load.above(busy):
		add(&wait, "load", "the owner's load is "+load.tenths())
	}
	if seen["NetworkMetered"].truth() {
		add(&wait, "metered", "the network is metered")
	}
	if !connected {
		add(&wait, "vpn", "the VPN has no connection to its other end")
	}
	if draining {
		add(&wait, "draining", "no more jobs are wanted")
	}
	return leave, wait, nil
}

// ownerBack is whether the owner is here, or cannot be seen, so that jobs
// must leave for them: the slot is then in HTCondor's Owner state, as on a
// Mac.
func ownerBack(leave []htcep.Reason) bool {
	for _, r := range leave {
		if r.Category == "owner" || r.Category == "unseen" {
			return true
		}
	}
	return false
}

// blockedBy are the categories of what keeps jobs off, each once, in order.
func blockedBy(leave, wait []htcep.Reason) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, r := range append(append([]htcep.Reason{}, leave...), wait...) {
		if !seen[r.Category] {
			seen[r.Category] = true
			out = append(out, r.Category)
		}
	}
	return out
}

// decision is whether jobs may start, must leave and must die at once; and
// why.
type decision struct {
	mayStart, mustLeave, mustDie bool
	why                          string
}

// state is the decision as the log says it.
func (d decision) state() string {
	switch {
	case d.mayStart:
		return "jobs may start"
	case d.mustLeave:
		return "jobs must leave"
	}
	return "no job may start"
}

// decide decides.
func decide(seen map[string]value, disk int64, fault string, draining bool, limits map[string]string, connected bool,
	now float64) (decision, error) {
	limit, ok := limitsOf(limits)
	if !ok {
		return decision{mustLeave: true, why: errNotConfigured.Error()}, nil
	}
	leave, wait, err := reasons(seen, disk, fault, draining, limits, connected, now)
	if err != nil {
		return decision{}, err
	}
	idle, load, memory := seen["OwnerIdleSeconds"], seen["OwnerLoad"], seen["HostMemAvailableMb"]
	var texts []string
	for _, r := range append(append([]htcep.Reason{}, leave...), wait...) {
		texts = append(texts, r.Text)
	}
	why := strings.Join(texts, "; ")
	if why == "" {
		why = fmt.Sprintf("idle for %d min, load %s, %s MB of memory and %d MB of disk free", idle.minutes(), load.tenths(), memory, disk)
	}
	return decision{
		mayStart:  len(leave) == 0 && len(wait) == 0,
		mustLeave: len(leave) > 0,
		mustDie:   memory.defined() && memory.less(limit["HURRY_FREE_MB"]),
		why:       why,
	}, nil
}

// faultState is where the probe keeps its last answer of whether the
// machine can take jobs, for the runs after it: the condor user's.
var faultState = "/var/lib/condor/owner-probe-fault"

// A fault that cannot be told, as when Docker is slow to answer, keeps the
// last answer that could for up to keepMisses runs and keepFor seconds.
const (
	keepMisses = 2
	keepFor    = 30
)

// steadyFault is why no job may start, when that is known; when it is not,
// the last answer that was known, while that is recent enough, and else why.
// The answer is kept at path.
func steadyFault(path, why string, known bool, now float64) string {
	if known {
		saveFault(path, now, 0, why)
		return why
	}
	text, _ := htcep.Read(path)
	head, last, _ := strings.Cut(text, "\n")
	var at float64
	var misses int
	if _, err := fmt.Sscanf(head, "%f %d", &at, &misses); err == nil && misses < keepMisses && at <= now && now-at <= keepFor {
		saveFault(path, at, misses+1, last)
		return last
	}
	return why
}

// saveFault keeps an answer, all at once.
func saveFault(path string, at float64, misses int, why string) {
	text := fmt.Sprintf("%s %d\n%s", htcep.FormatFloat(at), misses, why)
	if os.WriteFile(path+".new", []byte(text), 0o600) == nil {
		_ = os.Rename(path+".new", path)
	}
}
