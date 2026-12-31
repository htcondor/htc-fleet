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

// Package watch watches the owner of this machine, and tells the execution
// point what is seen.
//
// This has a container of its own because it needs the host's process
// numbers, and what runs next to HTCondor can be read by jobs through file
// transfer.
//
// In WSL the owner is on Windows, whose report, /run/htc-wsl/owner, says how
// long they have been idle, how busy they keep the processors, whether the PC
// runs on its battery, and whether its network is metered. Elsewhere
// htc-zygote says whether the network is metered. nvidia-smi in WSL cannot
// see Windows' processes, so the owner's use of a GPU that Windows lends is
// for Windows to report too: gpuFields.
//
// HostUtcOffset is the machine's time zone now, in seconds east of UTC, from
// the copy of /etc/localtime that htc-zygote keeps.
package watch

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// Where the watcher reads and writes.
var (
	reportPath = "/run/htc-ep/owner"
	agentPath  = "/run/htc-zygote/host/owner"     // whether the owner has paused this machine, and the network is metered
	localtime  = "/run/htc-zygote/host/localtime" // the machine's /etc/localtime; empty for UTC
	sessions   = "/run/systemd/sessions"
	ours       = "/host/cgroup" // /sys/fs/cgroup/htc.slice, where everything of CHTC's runs
	terminals  = []string{"/host/dev/pts/[0-9]*", "/host/dev/tty[0-9]*"}
	windows    = "/run/htc-wsl/owner" // in WSL: what Windows sees of its owner
)

// fresh is the seconds that Windows' report stays good.
const fresh = 15

// clockTicks are the ticks of a second in /proc/stat: USER_HZ.
const clockTicks = 100

// read is the text of a file, or "" if it cannot be read.
func read(path string) string {
	text, _ := htcep.Read(path)
	return text
}

// run is the output of a command, and whether it succeeded.
func run(cmd *exec.Cmd) (string, bool) {
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return string(out), true
}

// command is a command that is killed after timeout.
func command(timeout time.Duration, name string, args ...string) (*exec.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // nvidia-smi and gdbus
	cmd.WaitDelay = time.Second
	return cmd, cancel
}

var (
	notPaused = regexp.MustCompile(`(?m)^OwnerPaused = False$`)
	isMetered = regexp.MustCompile(`(?m)^NetworkMetered = True$`)
)

// paused is whether the owner has paused the machine: true unless the agent
// says otherwise.
func paused(agent string) bool { return !notPaused.MatchString(agent) }

// metered is whether the agent says that the network is metered: false
// unless it does.
func metered(agent string) bool { return isMetered.MatchString(agent) }

// utcOffset is the machine's offset from UTC at now, in seconds, and whether
// it can be known.
func utcOffset(now float64, path string) (int, bool) {
	f, err := os.Open(path) //nolint:gosec // htc-zygote's copy of /etc/localtime
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 1<<16))
	if err != nil {
		return 0, false
	}
	if len(data) == 0 {
		return 0, true
	}
	zone, err := time.LoadLocationFromTZData("", asVersion3(data))
	if err != nil || math.IsNaN(now) || math.IsInf(now, 0) {
		return 0, false
	}
	sec := math.Floor(now)
	_, offset := time.Unix(int64(sec), int64((now-sec)*1e9)).In(zone).Zone()
	return offset, true
}

// asVersion3 is a TZif file of version 4 marked as version 3, which Go
// reads; other files as they are. Version 4 differs only in its table of
// leap seconds, which Go does not use.
func asVersion3(data []byte) []byte {
	if len(data) > 4 && string(data[:4]) == "TZif" && data[4] == '4' {
		data[4] = '3'
	}
	return data
}

var memAvailable = regexp.MustCompile(`(?m)^MemAvailable:\s+(\d+) kB`)

// memAvailableMB is MemAvailable in /proc/meminfo, in MB.
func memAvailableMB(meminfo string) (int64, bool) {
	m := memAvailable.FindStringSubmatch(meminfo)
	if m == nil {
		return 0, false
	}
	kb, err := strconv.ParseInt(m[1], 10, 64)
	return kb / 1024, err == nil
}

// ourPIDs are the processes under htc.slice, and whether it can be read.
func ourPIDs() (map[int]bool, bool) {
	if _, err := os.Stat(filepath.Join(ours, "cgroup.procs")); err != nil {
		return nil, false
	}
	pids := map[int]bool{}
	_ = filepath.WalkDir(ours, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // a cgroup that has just gone
		}
		if path != ours && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "cgroup.procs" && !d.IsDir() {
			for _, p := range strings.Fields(read(path)) {
				if pid, err := strconv.Atoi(p); err == nil {
					pids[pid] = true
				}
			}
		}
		return nil
	})
	return pids, true
}

// Where the GPU's driver and device are seen.
var (
	nvidiaGPUs = "/proc/driver/nvidia/gpus/*"
	nvidiactl  = "/host/dev/nvidiactl"
)

// gpuOnHost is whether the machine has an NVIDIA GPU, whether or not this
// container was given it.
func gpuOnHost() bool {
	if gpus, _ := filepath.Glob(nvidiaGPUs); len(gpus) > 0 {
		return true
	}
	_, err := os.Stat(nvidiactl)
	return err == nil
}

// gpu is how the watcher asks about the GPU.
var gpu = struct {
	haveSMI func() bool           // whether there is nvidia-smi
	onHost  func() bool           // whether the machine has an NVIDIA GPU
	query   func() (string, bool) // nvidia-smi's list of the processes on the GPU
	ours    func() (map[int]bool, bool)
	alive   func(pid string) bool
}{
	haveSMI: func() bool { _, err := exec.LookPath("nvidia-smi"); return err == nil },
	onHost:  gpuOnHost,
	query: func() (string, bool) {
		cmd, cancel := command(3*time.Second, "nvidia-smi", "--query-compute-apps=pid", "--format=csv,noheader")
		defer cancel()
		return run(cmd)
	},
	ours: ourPIDs,
	alive: func(pid string) bool {
		_, err := os.Stat("/proc/" + pid)
		return err == nil
	},
}

// ownerGPUProcs is how many processes outside our slice are using the GPU,
// or nil if that is unknown.
func ownerGPUProcs() any {
	if !gpu.haveSMI() {
		// Without the tool, nobody can be seen on a GPU that is there.
		if gpu.onHost() {
			return nil
		}
		return int64(0)
	}
	out, ok := gpu.query()
	pids, oursOK := gpu.ours()
	n, known := countOwners(out, ok, pids, oursOK, gpu.alive)
	if !known {
		return nil
	}
	return int64(n)
}

var gpuPID = regexp.MustCompile(`(?m)^\s*(\d+)\s*$`)

// countOwners is how many of the processes in nvidia-smi's output are alive
// and not ours, and whether that is known.
func countOwners(out string, ok bool, ours map[int]bool, oursOK bool, alive func(pid string) bool) (int, bool) {
	if !ok || !oursOK {
		return 0, false
	}
	owners := map[int]bool{}
	for _, m := range gpuPID.FindAllStringSubmatch(out, -1) {
		pid, err := strconv.Atoi(m[1])
		if err == nil && alive(m[1]) && !ours[pid] {
			owners[pid] = true
		}
	}
	return len(owners), true
}

// A value that cannot be read for a moment, as when nvidia-smi or gdbus is
// slow to answer, keeps its last reading for up to keepMisses samples and
// keepFor seconds; after that it is unknown.
const (
	keepMisses = 2
	keepFor    = 30
)

// kept is the last reading of a value, and how many samples have failed
// since.
type kept struct {
	value  any
	at     float64
	misses int
}

// update is a sample's value, or nil if it failed: then the last reading,
// while it is recent enough, or nil.
func (k *kept) update(v any, now float64) any {
	if v != nil {
		k.value, k.at, k.misses = v, now, 0
		return v
	}
	k.misses++
	if k.value != nil && k.misses <= keepMisses && now-k.at <= keepFor {
		return k.value
	}
	return nil
}

// sample is a moment's account of the processors: when, in seconds, and the
// busy seconds of all of them and of ours.
type sample struct{ when, busy, ours float64 }

// load is how many processors the owner keeps busy, averaged over a minute.
type load struct {
	samples []sample
	sample  func() (sample, bool)
}

var (
	cpuLine   = regexp.MustCompile(`^cpu +(.*)`)
	usageUsec = regexp.MustCompile(`(?m)^usage_usec (\d+)$`)
)

// sampleOf reads /proc/stat and our cgroup's cpu.stat, at when.
func sampleOf(when float64, stat, cpu string) (sample, bool) {
	s, u := cpuLine.FindStringSubmatch(stat), usageUsec.FindStringSubmatch(cpu)
	if s == nil || u == nil {
		return sample{}, false
	}
	var ticks []int64
	for _, f := range strings.Fields(s[1]) {
		n, err := strconv.ParseInt(f, 10, 64)
		if err != nil {
			return sample{}, false
		}
		ticks = append(ticks, n)
	}
	// user, nice, system, idle, iowait, irq, softirq, steal; guest time is
	// in user time
	var busy int64
	for i, n := range ticks {
		if i < 3 || i >= 5 && i < 8 {
			busy += n
		}
	}
	usec, err := strconv.ParseInt(u[1], 10, 64)
	if err != nil {
		return sample{}, false
	}
	return sample{when, float64(busy) / clockTicks, float64(usec) / 1e6}, true
}

// measure is the owner's load over the last minute, or nil until there are
// 10 seconds of samples.
func (l *load) measure() any {
	now, ok := l.sample()
	if !ok {
		l.samples = nil
		return nil
	}
	kept := l.samples[:0]
	for _, s := range l.samples {
		if now.when-s.when <= 60 {
			kept = append(kept, s)
		}
	}
	kept = append(kept, now)
	l.samples = kept
	first := l.samples[0]
	if now.when-first.when < 10 {
		return nil
	}
	return round2(max(0.0, (now.busy-first.busy)-(now.ours-first.ours)) / (now.when - first.when))
}

// round2 rounds to two decimal places, halves to even.
func round2(f float64) float64 {
	r, err := strconv.ParseFloat(strconv.FormatFloat(f, 'f', 2, 64), 64)
	if err != nil {
		return f
	}
	return r
}

var sessionLine = regexp.MustCompile(`(?m)^([A-Z_]+)=(.*)$`)

// graphicalSessions are the users with a desktop open, as uids, and whether
// logind's records can be read.
func graphicalSessions(dir string) ([]int, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	var uids []int
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".ref") {
			continue
		}
		text, ok := htcep.Read(filepath.Join(dir, name))
		if !ok {
			continue // it has just ended
		}
		props := map[string]string{}
		for _, m := range sessionLine.FindAllStringSubmatch(text, -1) {
			props[m[1]] = m[2]
		}
		switch props["TYPE"] {
		case "x11", "wayland", "mir":
		default:
			continue
		}
		if !strings.HasPrefix(props["CLASS"], "user") || props["STATE"] == "closing" {
			continue
		}
		if uid, err := strconv.Atoi(props["UID"]); err == nil && !slices.Contains(uids, uid) {
			uids = append(uids, uid)
		}
	}
	slices.Sort(uids)
	return uids, true
}

// proc is a process, and its group.
type proc struct{ pid, gid int }

var gidLine = regexp.MustCompile(`(?m)^Gid:\s+(\d+)`)

// processesOf are a user's processes and their groups, the likeliest to be in
// the desktop session first.
func processesOf(uid int) []proc {
	paths, _ := filepath.Glob("/proc/[0-9]*")
	type found struct {
		later bool
		proc
	}
	var all []found
	for _, path := range paths {
		owner, ok := ownerOf(path)
		if !ok || owner != uid {
			continue
		}
		name := strings.TrimSpace(read(path + "/comm"))
		m := gidLine.FindStringSubmatch(read(path + "/status"))
		pid, err := strconv.Atoi(path[len("/proc/"):])
		if m == nil || err != nil {
			continue
		}
		gid, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		later := name != "dbus-daemon" && name != "dbus-broker" && name != "gnome-shell"
		all = append(all, found{later, proc{pid, gid}})
	}
	slices.SortFunc(all, func(a, b found) int {
		switch {
		case a.later != b.later:
			if a.later {
				return 1
			}
			return -1
		case a.pid != b.pid:
			return a.pid - b.pid
		}
		return a.gid - b.gid
	})
	out := make([]proc, len(all))
	for i, f := range all {
		out[i] = f.proc
	}
	return out
}

var idleTime = regexp.MustCompile(`uint64 (\d+)`)

// askAs is the output of a command run as a user, with only the given
// environment, and whether it succeeded.
func askAs(uid, gid int, env []string, name string, args ...string) (string, bool) {
	path := lookPath(name, env)
	if path == "" {
		return "", false
	}
	cmd, cancel := command(3*time.Second, path, args...)
	defer cancel()
	cmd.Env, cmd.Dir = env, "/"
	if !asUser(cmd, uid, gid) {
		return "", false
	}
	return run(cmd)
}

// lookPath is where the PATH of env finds a program, or "".
func lookPath(name string, env []string) string {
	path := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		file := filepath.Join(dir, name)
		if fi, err := os.Stat(file); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return file
		}
	}
	return ""
}

// desktopIdle is the seconds since the last key or pointer event, from GNOME,
// and whether it says.
//
// The session's bus answers only its own user, so the question is asked as
// that user, and the bus is reached through the file system that one of the
// user's processes sees.
func desktopIdle(uid int, procs []proc, ask func(uid, gid int, env []string) (string, bool)) (int64, bool) {
	path, ok := os.LookupEnv("PATH")
	if !ok {
		path = "/usr/bin"
	}
	for _, p := range procs[:min(len(procs), 20)] {
		env := []string{"PATH=" + path, fmt.Sprintf("DBUS_SESSION_BUS_ADDRESS=unix:path=/proc/%d/root/run/user/%d/bus", p.pid, uid)}
		out, _ := ask(uid, p.gid, env)
		if m := idleTime.FindStringSubmatch(out); m != nil {
			if ms, err := strconv.ParseInt(m[1], 10, 64); err == nil {
				return ms / 1000, true
			}
		}
	}
	return 0, false
}

// askGNOME asks GNOME's idle monitor, as a user.
func askGNOME(uid, gid int, env []string) (string, bool) {
	return askAs(uid, gid, env, "gdbus", "call", "--session", "--dest", "org.gnome.Mutter.IdleMonitor",
		"--object-path", "/org/gnome/Mutter/IdleMonitor/Core", "--method", "org.gnome.Mutter.IdleMonitor.GetIdletime")
}

// terminalIdle is the seconds since anything was typed in any terminal, SSH
// sessions included, and false if none is open.
func terminalIdle(now float64, paths []string) (int64, bool) {
	idle, found := int64(0), false
	for _, path := range paths {
		atime, ok := accessed(path)
		if !ok {
			continue
		}
		d := now - atime
		if math.IsNaN(d) || math.IsInf(d, 0) {
			continue
		}
		i := max(0, int64(d))
		if !found || i < idle {
			idle, found = i, true
		}
	}
	return idle, found
}

// terminalPaths are the terminals open now.
func terminalPaths() []string {
	var out []string
	for _, pattern := range terminals {
		found, _ := filepath.Glob(pattern)
		out = append(out, found...)
	}
	return out
}

// uptimeText is the first field of /proc/uptime, or "0".
func uptimeText() string {
	text := read("/proc/uptime")
	if text == "" {
		text = "0"
	}
	if f := strings.Fields(text); len(f) > 0 {
		return f[0]
	}
	return ""
}

// ownerIdle is the seconds since the owner did anything, or nil if that is
// unknown. A desktop that cannot be read counts as in use.
func ownerIdle(users []int, usersOK bool, terminal int64, terminalOK bool, uptime string, desktop func(uid int) (int64, bool)) any {
	if !usersOK || !terminalOK {
		return nil
	}
	var up float64
	if f := strings.Fields(uptime); len(f) > 0 {
		up, _ = strconv.ParseFloat(f[0], 64)
	}
	idle := min(int64(up), terminal)
	for _, uid := range users {
		d, _ := desktop(uid)
		idle = min(idle, d)
	}
	return idle
}

// keptFor are the last readings of the desktops of users, without those of
// users who no longer have one.
func keptFor(was map[int]*kept, users []int) map[int]*kept {
	out := map[int]*kept{}
	for _, uid := range users {
		if k, ok := was[uid]; ok {
			out[uid] = k
		} else {
			out[uid] = &kept{}
		}
	}
	return out
}

// steadyDesktop is desktop, with each user's last reading kept for a while
// when it fails.
func steadyDesktop(readings map[int]*kept, now float64, desktop func(uid int) (int64, bool)) func(uid int) (int64, bool) {
	return func(uid int) (int64, bool) {
		var v any
		if d, ok := desktop(uid); ok {
			v = d
		}
		k, ok := readings[uid]
		if !ok {
			k = &kept{}
			readings[uid] = k
		}
		if d, ok := k.update(v, now).(int64); ok {
			return d, true
		}
		return 0, false
	}
}

var (
	windowsLine  = regexp.MustCompile(`(?m)^(\w+) = (.*)$`)
	windowsWhole = regexp.MustCompile(`^\d+$`)
	windowsLoad  = regexp.MustCompile(`^\d+(\.\d+)?$`)
)

// A kind is how a value of Windows' report reads.
type kind int

const (
	whole kind = iota
	fraction
	flag
	words
)

// A windowsField is a value of Windows' report, and how it reads.
type windowsField struct {
	name string
	kind kind
}

// gpuFields are what htc-wsl reports of the owner's use of the GPU that
// Windows lends, and how each reads. Without GPUMeasurementOK = True the rest
// may be missing, and GPUMeasurementReason says why.
var gpuFields = []windowsField{
	{"OwnerGPUIdleSeconds", whole}, {"GPUMeasurementOK", flag}, {"GPUMeasurementReason", words},
	{"OwnerFullScreen", flag}, {"OwnerGPULoad", fraction}, {"OwnerGPULoadPeak", fraction},
	{"OwnerGPUVideoLoad", fraction}, {"OwnerGPUMemoryMB", whole}, {"FleetGPUMemoryMB", whole},
	{"GPUTotalMemoryMB", whole},
}

// windowsFields are all that watch takes from Windows' report.
// OwnerUnseenReason says why OwnerIdleSeconds is undefined when htc-wsl can
// tell: a session it cannot see. An older htc-wsl leaves it out.
var windowsFields = append([]windowsField{{"OwnerIdleSeconds", whole}, {"OwnerUnseenReason", words}, {"OwnerLoad", fraction},
	{"OwnerOnBattery", flag}, {"NetworkMetered", flag}}, gpuFields...)

// reasonFields are values that say why others are unknown, and are missing
// otherwise.
var reasonFields = []string{"OwnerUnseenReason"}

// parse is a value of Windows' report, or nil if it is missing or not of its
// kind.
func parse(k kind, s string) any {
	switch k {
	case whole:
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && windowsWhole.MatchString(s) {
			return n
		}
	case fraction:
		if f, err := strconv.ParseFloat(s, 64); windowsLoad.MatchString(s) && (err == nil || math.IsInf(f, 0)) {
			return f
		}
	case flag:
		switch s {
		case "True":
			return true
		case "False":
			return false
		}
	case words:
		if s != "" && s != "undefined" {
			return s
		}
	}
	return nil
}

// windowsOwner is, in WSL, what Windows says of its owner; nil elsewhere. A
// report that is missing or old leaves everything unknown.
func windowsOwner(now float64) []field {
	if fi, err := os.Stat(filepath.Dir(windows)); err != nil || !fi.IsDir() {
		return nil
	}
	values := map[string]string{}
	for _, m := range windowsLine.FindAllStringSubmatch(read(windows), -1) {
		values[m[1]] = m[2]
	}
	t, err := strconv.ParseFloat(values["Time"], 64)
	current := err == nil && 0 <= now-t && now-t < fresh
	out := make([]field, len(windowsFields))
	for i, f := range windowsFields {
		out[i].name = f.name
		if current {
			out[i].value = parse(f.kind, values[f.name])
		}
	}
	return out
}

// field is a line of the report: a name, and a value that is nil for
// undefined, a bool, an int64, a float64 or a string.
type field struct {
	name  string
	value any
}

// text is a value as the report writes it.
func text(v any) string {
	switch v := v.(type) {
	case nil:
		return "undefined"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return htcep.FormatFloat(v)
	case string:
		return v
	}
	return fmt.Sprint(v)
}

// get is the value of a name in fields, or nil.
func get(fields []field, name string) any {
	for _, f := range fields {
		if f.name == name {
			return f.value
		}
	}
	return nil
}

// writeReport writes the report where the execution point reads it, all at
// once.
func writeReport(path string, fields []field) error {
	var b strings.Builder
	for _, f := range fields {
		fmt.Fprintf(&b, "%s = %s\n", f.name, text(f.value))
	}
	if err := os.WriteFile(path+".new", []byte(b.String()), 0o666); err != nil { //nolint:gosec // owner-probe reads it, as another user
		return err
	}
	return os.Rename(path+".new", path)
}

// presence says when the owner comes, and when the owner has been away for a
// while.
type presence struct {
	here *bool
	last float64
}

// awayFor is the seconds after which an owner who has gone is said to be
// away.
const awayFor = 300

// update is a line for the log, or "".
func (p *presence) update(fields []field, now float64) string {
	idle, gpu := get(fields, "OwnerIdleSeconds"), get(fields, "OwnerGpuProcs")
	var why []string
	if truth(get(fields, "OwnerPaused")) {
		why = append(why, "jobs are paused")
	}
	if truth(get(fields, "OwnerOnBattery")) {
		why = append(why, "on battery power")
	}
	if idle == nil || gpu == nil {
		unseen := "their activity cannot be seen"
		if reason, ok := get(fields, "OwnerUnseenReason").(string); ok && idle == nil {
			unseen += ": " + reason
		}
		why = append(why, unseen)
	}
	if n, ok := idle.(int64); ok && n < 60 {
		why = append(why, fmt.Sprintf("active %d s ago", n))
	}
	if truth(gpu) {
		why = append(why, fmt.Sprintf("%s processes on the GPU", text(gpu)))
	}
	yes, no := true, false
	switch {
	case len(why) > 0:
		p.last = now
		if p.here == nil || !*p.here {
			p.here = &yes
			return "the owner is here: " + strings.Join(why, ", ")
		}
	case p.here == nil || *p.here && now-p.last >= awayFor:
		p.here = &no
		return fmt.Sprintf("the owner is away: idle for %s s, nothing on the GPU", text(idle))
	}
	return ""
}

// truth is whether a value counts as yes.
func truth(v any) bool {
	switch v := v.(type) {
	case bool:
		return v
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	case string:
		return v != ""
	}
	return false
}

// Main watches the owner every 5 seconds, and writes what it sees.
func Main([]string) int {
	start := time.Now()
	clock := func() float64 { return time.Since(start).Seconds() }
	l := &load{sample: func() (sample, bool) {
		return sampleOf(clock(), read("/proc/stat"), read(filepath.Join(ours, "cpu.stat")))
	}}
	var p presence
	var said []string
	saidYet := false
	var gpus kept
	desktops := map[int]*kept{}
	for {
		up := htcep.Uptime()
		var fields []field
		agent := read(agentPath)
		if w := windowsOwner(up); w == nil {
			users, usersOK := graphicalSessions(sessions)
			terminal, terminalOK := terminalIdle(float64(time.Now().UnixNano())/1e9, terminalPaths())
			desktops = keptFor(desktops, users)
			desktop := steadyDesktop(desktops, clock(), func(uid int) (int64, bool) {
				return desktopIdle(uid, processesOf(uid), askGNOME)
			})
			fields = []field{
				{"OwnerPaused", paused(agent)},
				{"OwnerIdleSeconds", ownerIdle(users, usersOK, terminal, terminalOK, uptimeText(), desktop)},
				{"OwnerGpuProcs", gpus.update(ownerGPUProcs(), clock())},
				{"OwnerLoad", l.measure()},
				{"NetworkMetered", metered(agent)},
			}
		} else {
			// Nobody but the jobs uses the distribution, and nvidia-smi here
			// cannot see the owner on Windows: their use of the GPU comes in
			// Windows' report.
			fields = append([]field{{"OwnerPaused", paused(agent)}, {"OwnerGpuProcs", int64(0)}}, w...)
		}
		var mem, offset any
		if n, ok := memAvailableMB(read("/proc/meminfo")); ok {
			mem = n
		}
		if n, ok := utcOffset(float64(time.Now().UnixNano())/1e9, localtime); ok {
			offset = n
		}
		fields = append(fields, field{"HostMemAvailableMb", mem}, field{"HostUtcOffset", offset}, field{"Time", uptimeText()})
		if err := writeReport(reportPath, fields); err != nil {
			fmt.Fprintf(os.Stderr, "watch: %v\n", err)
			return 1
		}
		if line := p.update(fields, clock()); line != "" {
			fmt.Println("watch: " + line)
		}
		if unknown := unknowns(fields); !saidYet || !slices.Equal(unknown, said) {
			if len(unknown) > 0 {
				fmt.Println("watch: cannot tell: " + strings.Join(unknown, ", "))
			} else {
				fmt.Println("watch: everything can be seen")
			}
			said, saidYet = unknown, true
		}
		time.Sleep(5 * time.Second)
	}
}

// unknowns are the names of the values that are not known, in order.
// Without a measurement of the GPU, GPUMeasurementReason says why, and its
// values are left out.
func unknowns(fields []field) []string {
	gpuOff := get(fields, "GPUMeasurementOK") != true
	out := []string{}
	for _, f := range fields {
		if f.value == nil && !slices.Contains(reasonFields, f.name) &&
			!(gpuOff && slices.ContainsFunc(gpuFields, func(g windowsField) bool { return g.name == f.name })) {
			out = append(out, f.name)
		}
	}
	slices.Sort(out)
	return out
}
