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

package watch

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestOwnerGPUProcs(t *testing.T) {
	ours := map[int]bool{10: true, 11: true}
	everyone := func(string) bool { return true }
	for _, c := range []struct {
		name   string
		out    string
		ok     bool
		ours   map[int]bool
		oursOK bool
		alive  func(string) bool
		want   any
	}{
		{"our jobs do not count as the owner", "10\n", true, ours, true, everyone, 0},
		{"the owner's containers and shells count", "10\n20\n30\n", true, ours, true, everyone, 2},
		{"a process that has exited does not count", "99\n", true, ours, true, func(string) bool { return false }, 0},
		{"an idle GPU", "", true, ours, true, everyone, 0},
		{"a failed query is unknown, not zero", "", false, ours, true, everyone, nil},
		{"an unreadable slice is unknown", "10\n", true, nil, false, everyone, nil},
	} {
		n, known := countOwners(c.out, c.ok, c.ours, c.oursOK, c.alive)
		var got any
		if known {
			got = n
		}
		if got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func withGPU(t *testing.T, have, onHost bool, query func() (string, bool)) {
	t.Helper()
	was := gpu
	t.Cleanup(func() { gpu = was })
	gpu.haveSMI = func() bool { return have }
	gpu.onHost = func() bool { return onHost }
	gpu.query = query
	gpu.ours = func() (map[int]bool, bool) { return map[int]bool{}, true }
}

func TestNobodyUsesAGPUThatIsNotThere(t *testing.T) {
	withGPU(t, false, false, func() (string, bool) { t.Error("asked nvidia-smi"); return "", false })
	if got := ownerGPUProcs(); got != int64(0) {
		t.Errorf("%v", got)
	}
}

func TestAGPUThatCannotBeAskedIsUnknown(t *testing.T) {
	withGPU(t, false, true, nil)
	if got := ownerGPUProcs(); got != nil {
		t.Errorf("%v", got)
	}
}

func TestTheHostsGPUIsSeenFromItsDriverOrDevice(t *testing.T) {
	wasGPUs, wasCtl := nvidiaGPUs, nvidiactl
	defer func() { nvidiaGPUs, nvidiactl = wasGPUs, wasCtl }()
	for _, c := range []struct {
		gpus, device, here bool
	}{{false, false, false}, {true, false, true}, {false, true, true}} {
		dir := t.TempDir()
		nvidiaGPUs, nvidiactl = filepath.Join(dir, "gpus", "*"), filepath.Join(dir, "nvidiactl")
		if c.gpus {
			if err := os.MkdirAll(filepath.Join(dir, "gpus", "0000:01:00.0"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if c.device {
			if err := os.WriteFile(nvidiactl, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := gpuOnHost(); got != c.here {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

func TestOurProcessesAreAllThoseUnderTheSlice(t *testing.T) {
	was := ours
	defer func() { ours = was }()
	ours = t.TempDir()
	if _, ok := ourPIDs(); ok {
		t.Error("a slice without cgroup.procs was read")
	}
	if err := os.MkdirAll(filepath.Join(ours, "htc-jobs.slice", "docker-abc.scope"), 0o755); err != nil {
		t.Fatal(err)
	}
	for where, pids := range map[string]string{"": "", "htc-jobs.slice": "", "htc-jobs.slice/docker-abc.scope": "7\n8\n"} {
		if err := os.WriteFile(filepath.Join(ours, where, "cgroup.procs"), []byte(pids), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, ok := ourPIDs()
	if !ok || !reflect.DeepEqual(got, map[int]bool{7: true, 8: true}) {
		t.Errorf("%v, %v", got, ok)
	}
}

func idle(desktops map[int]*int64, desktopsOK bool, terminal *int64) any {
	var users []int
	for uid := range desktops {
		users = append(users, uid)
	}
	slices.Sort(users)
	var term int64
	if terminal != nil {
		term = *terminal
	}
	return ownerIdle(users, desktopsOK, term, terminal != nil, "90000.0", func(uid int) (int64, bool) {
		if d := desktops[uid]; d != nil {
			return *d, true
		}
		return 0, false
	})
}

func n(v int64) *int64 { return &v }

func TestOwnerIdle(t *testing.T) {
	for _, c := range []struct {
		name       string
		desktops   map[int]*int64
		desktopsOK bool
		terminal   *int64
		want       any
	}{
		{"nobody logged in", map[int]*int64{}, true, n(90000), int64(90000)},
		{"the most recent activity wins", map[int]*int64{1000: n(4000), 1001: n(70)}, true, n(500), int64(70)},
		{"the most recent activity wins", map[int]*int64{1000: n(4000)}, true, n(3), int64(3)},
		{"an unreadable desktop is in use", map[int]*int64{1000: nil}, true, n(90000), int64(0)},
		{"unreadable sessions are unknown", nil, false, n(90000), nil},
		{"unreadable terminals are unknown", map[int]*int64{}, true, nil, nil},
	} {
		if got := idle(c.desktops, c.desktopsOK, c.terminal); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if got := ownerIdle(nil, true, 90000, true, "1200.75 3.0", nil); got != int64(1200) {
		t.Errorf("since the machine started: %v", got)
	}
}

func TestGNOMEReportsMilliseconds(t *testing.T) {
	got, ok := desktopIdle(1000, []proc{{42, 1000}}, func(int, int, []string) (string, bool) { return "(uint64 125499,)\n", true })
	if !ok || got != 125 {
		t.Errorf("%d, %v", got, ok)
	}
}

func TestTheBusIsAskedAsItsUserUntilAProcessLeadsToIt(t *testing.T) {
	type asked struct {
		uid, gid int
		bus      string
	}
	var got []asked
	ask := func(uid, gid int, env []string) (string, bool) {
		got = append(got, asked{uid, gid, env[1]})
		if len(got) == 2 {
			return "(uint64 9000,)", true
		}
		return "", false
	}
	idle, ok := desktopIdle(1000, []proc{{42, 1000}, {43, 1000}, {44, 1000}}, ask)
	if !ok || idle != 9 {
		t.Errorf("%d, %v", idle, ok)
	}
	want := []asked{{1000, 1000, "DBUS_SESSION_BUS_ADDRESS=unix:path=/proc/42/root/run/user/1000/bus"},
		{1000, 1000, "DBUS_SESSION_BUS_ADDRESS=unix:path=/proc/43/root/run/user/1000/bus"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("asked %v", got)
	}
}

func TestAUserWithoutProcessesIsUnknown(t *testing.T) {
	if _, ok := desktopIdle(1000, nil, nil); ok {
		t.Error("known")
	}
}

func TestOnlyOpenDesktopsOfPeopleCount(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"1":     "UID=1000\nTYPE=wayland\nCLASS=user\nSTATE=active\n",
		"2":     "UID=1001\nTYPE=tty\nCLASS=user\nSTATE=active\n",
		"c1":    "UID=120\nTYPE=wayland\nCLASS=greeter\nSTATE=active\n",
		"4":     "UID=1002\nTYPE=x11\nCLASS=user\nSTATE=closing\n",
		"5":     "UID=1003\nTYPE=x11\nCLASS=user-early\nSTATE=online\n",
		"1.ref": "UID=9\nTYPE=wayland\nCLASS=user\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, ok := graphicalSessions(dir); !ok || !reflect.DeepEqual(got, []int{1000, 1003}) {
		t.Errorf("%v, %v", got, ok)
	}
	if _, ok := graphicalSessions(filepath.Join(dir, "nonexistent")); ok {
		t.Error("sessions read from nowhere")
	}
}

func TestOnlyAClearNoCountsAsNotPaused(t *testing.T) {
	for text, want := range map[string]bool{"": true, "OwnerPaused = True\n": true, "OwnerPaused = Fals": true,
		"X = 1\nOwnerPaused = False\n": false} {
		if got := paused(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

func TestOnlyAClearYesCountsAsMetered(t *testing.T) {
	for text, want := range map[string]bool{"": false, "OwnerPaused = True\n": false, "NetworkMetered = Tru\n": false,
		"OwnerPaused = False\nNetworkMetered = False\n": false, "OwnerPaused = False\nNetworkMetered = True\n": true} {
		if got := metered(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

func TestOurJobsDoNotCountInTheLoad(t *testing.T) {
	samples := []*sample{{0, 100, 50}, {5, 150, 100}, {20, 320, 250}, nil}
	l := &load{sample: func() (sample, bool) {
		s := samples[0]
		samples = samples[1:]
		if s == nil {
			return sample{}, false
		}
		return *s, true
	}}
	// 220 busy seconds in 20, 200 of them ours
	var got []any
	for range 4 {
		got = append(got, l.measure())
	}
	if !reflect.DeepEqual(got, []any{nil, nil, 1.0, nil}) {
		t.Errorf("%v", got)
	}
}

func TestSamples(t *testing.T) {
	got, ok := sampleOf(7, "cpu  100 20 30 4000 50 6 7 8 9 10\ncpu0 1 2 3\n", "usage_usec 2500000\nuser_usec 1\n")
	if want := (sample{7, (100 + 20 + 30 + 6 + 7 + 8) / 100.0, 2.5}); !ok || got != want {
		t.Errorf("%v, %v; want %v", got, ok, want)
	}
	if _, ok := sampleOf(7, "", "usage_usec 1\n"); ok {
		t.Error("sampled without /proc/stat")
	}
}

func TestClassAdSpelling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner")
	if err := writeReport(path, []field{{"OwnerPaused", false}, {"OwnerGpuProcs", nil}, {"OwnerLoad", 0.25}, {"Time", "5"}}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path) //nolint:gosec // a test's file
	if want := "OwnerPaused = False\nOwnerGpuProcs = undefined\nOwnerLoad = 0.25\nTime = 5\n"; err != nil || string(b) != want {
		t.Errorf("%q, %v", b, err)
	}
}

func TestFreeMemory(t *testing.T) {
	if got, ok := memAvailableMB("MemTotal: 9 kB\nMemAvailable:   20480 kB\n"); !ok || got != 20 {
		t.Errorf("%d, %v", got, ok)
	}
	if _, ok := memAvailableMB("MemTotal: 9 kB\n"); ok {
		t.Error("known")
	}
}

func windowsOwnerOf(t *testing.T, text *string, wsl bool) []field {
	t.Helper()
	was := windows
	defer func() { windows = was }()
	windows = filepath.Join(t.TempDir(), "htc-wsl", "owner")
	if wsl {
		if err := os.Mkdir(filepath.Dir(windows), 0o755); err != nil {
			t.Fatal(err)
		}
		if text != nil {
			if err := os.WriteFile(windows, []byte(*text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return windowsOwner(100)
}

func s(v string) *string { return &v }

// noGPU are the GPU's values that a report without them gives.
func noGPU() []field {
	out := []field{}
	for _, f := range gpuFields {
		out = append(out, field{f.name, nil})
	}
	return out
}

func TestWindowsOwner(t *testing.T) {
	if got := windowsOwnerOf(t, nil, false); got != nil {
		t.Errorf("not WSL: %v", got)
	}
	unknown := append([]field{{"OwnerIdleSeconds", nil}, {"OwnerUnseenReason", nil}, {"OwnerLoad", nil}, {"OwnerOnBattery", nil},
		{"NetworkMetered", nil}}, noGPU()...)
	for _, c := range []struct {
		text *string
		want []field
	}{
		{s("OwnerIdleSeconds = 600\nOwnerLoad = 0.25\nOwnerOnBattery = False\nNetworkMetered = True\nSessions = 1\nTime = 95.5\n"),
			append([]field{{"OwnerIdleSeconds", int64(600)}, {"OwnerUnseenReason", nil}, {"OwnerLoad", 0.25}, {"OwnerOnBattery", false},
				{"NetworkMetered", true}}, noGPU()...)},
		{s("OwnerIdleSeconds = 0\nOwnerLoad = undefined\nOwnerOnBattery = True\nTime = 99\n"),
			append([]field{{"OwnerIdleSeconds", int64(0)}, {"OwnerUnseenReason", nil}, {"OwnerLoad", nil}, {"OwnerOnBattery", true},
				{"NetworkMetered", nil}}, noGPU()...)},
		// A session that htc-wsl cannot see: why, from a newer htc-wsl.
		{s("OwnerIdleSeconds = undefined\nOwnerUnseenReason = the session of PC\\alice does not report its input\nOwnerLoad = 0.25\n" +
			"OwnerOnBattery = False\nNetworkMetered = False\nTime = 99\n"),
			append([]field{{"OwnerIdleSeconds", nil}, {"OwnerUnseenReason", `the session of PC\alice does not report its input`},
				{"OwnerLoad", 0.25}, {"OwnerOnBattery", false}, {"NetworkMetered", false}}, noGPU()...)},
		// Missing, old or from the future is unknown.
		{nil, unknown}, {s("OwnerIdleSeconds = 600\nTime = 80\n"), unknown}, {s("OwnerIdleSeconds = 600\nTime = 101\n"), unknown},
		{s("OwnerIdleSeconds = 600\n"), unknown}, {s("OwnerIdleSeconds = 600\nTime = soon\n"), unknown},
	} {
		if got := windowsOwnerOf(t, c.text, true); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: %v, want %v", c.text, got, c.want)
		}
	}
}

// chicago is a copy of America/Chicago from the system's time zones.
func chicago(t *testing.T) string {
	t.Helper()
	for _, root := range []string{"/usr/share/zoneinfo", "/usr/lib/zoneinfo", "/usr/share/lib/zoneinfo", "/etc/zoneinfo"} {
		path := filepath.Join(root, "America", "Chicago")
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	t.Skip("no America/Chicago")
	return ""
}

func TestTheOffset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "localtime")
	if _, ok := utcOffset(0, path); ok {
		t.Error("htc-zygote has not written it")
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := utcOffset(0, path); !ok || got != 0 {
		t.Errorf("the machine has no time zone: %d, %v", got, ok)
	}
	if err := os.WriteFile(path, []byte("not a time zone"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := utcOffset(0, path); ok {
		t.Error("read a time zone from nothing of the kind")
	}
	zone, err := os.ReadFile(chicago(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, zone, 0o600); err != nil { //nolint:gosec // a copy of a time zone
		t.Fatal(err)
	}
	noon := time.Date(2026, 12, 21, 12, 0, 0, 0, time.FixedZone("", -6*3600))
	if got, ok := utcOffset(float64(noon.Unix()), path); !ok || got != -6*3600 {
		t.Errorf("%d, %v", got, ok)
	}
}

func TestATimeZoneOfVersion4(t *testing.T) {
	zone, err := os.ReadFile(chicago(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(zone) < 5 || zone[4] < '2' {
		t.Skip("America/Chicago is of version 1")
	}
	zone[4] = '4'
	path := filepath.Join(t.TempDir(), "localtime")
	if err := os.WriteFile(path, zone, 0o600); err != nil { //nolint:gosec // a copy of a time zone
		t.Fatal(err)
	}
	noon := time.Date(2026, 12, 21, 12, 0, 0, 0, time.FixedZone("", -6*3600))
	if got, ok := utcOffset(float64(noon.Unix()), path); !ok || got != -6*3600 {
		t.Errorf("%d, %v", got, ok)
	}
}

func TestWhenTheClocksChange(t *testing.T) {
	zone := chicago(t)
	// The clocks go forward on Sunday 8 March 2026 at 2:00 and back on
	// Sunday 1 November at 2:00.
	for utc, want := range map[string]int{"2026-03-08T07:59": -6 * 3600, "2026-03-08T08:00": -5 * 3600,
		"2026-11-01T06:59": -5 * 3600, "2026-11-01T07:00": -6 * 3600} {
		when, err := time.Parse("2006-01-02T15:04", utc)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := utcOffset(float64(when.Unix()), zone); !ok || got != want {
			t.Errorf("%s: %d, %v; want %d", utc, got, ok, want)
		}
	}
}

func TestPresence(t *testing.T) {
	var p presence
	report := func(paused bool, idle, gpus any) []field {
		return []field{{"OwnerPaused", paused}, {"OwnerIdleSeconds", idle}, {"OwnerGpuProcs", gpus}}
	}
	for _, c := range []struct {
		fields []field
		now    float64
		want   string
	}{
		{report(false, int64(600), int64(0)), 0, "the owner is away: idle for 600 s, nothing on the GPU"},
		{report(false, int64(605), int64(0)), 5, ""},
		{report(false, int64(3), int64(2)), 10, "the owner is here: active 3 s ago, 2 processes on the GPU"},
		{report(true, nil, int64(0)), 15, ""},
		{report(false, int64(100), int64(0)), 20, ""},
		{report(false, int64(399), int64(0)), 314, ""},
		{report(false, int64(400), int64(0)), 315, "the owner is away: idle for 400 s, nothing on the GPU"},
		{report(true, nil, nil), 320, "the owner is here: jobs are paused, their activity cannot be seen"},
		{append(report(false, nil, int64(0)), field{"OwnerUnseenReason", `the session of PC\alice does not report its input`}), 325, ""},
		{report(false, int64(900), int64(0)), 900, "the owner is away: idle for 900 s, nothing on the GPU"},
		{append(report(false, nil, int64(0)), field{"OwnerUnseenReason", `the session of PC\alice does not report its input`}), 905,
			`the owner is here: their activity cannot be seen: the session of PC\alice does not report its input`},
		{[]field{{"OwnerPaused", false}, {"OwnerGpuProcs", int64(0)}, {"OwnerIdleSeconds", int64(900)}, {"OwnerOnBattery", true}}, 1000, ""},
	} {
		if got := p.update(c.fields, c.now); got != c.want {
			t.Errorf("at %v: %q, want %q", c.now, got, c.want)
		}
	}
}

func TestUnknowns(t *testing.T) {
	// OwnerUnseenReason is missing whenever everything can be seen.
	got := unknowns([]field{{"OwnerPaused", true}, {"OwnerUnseenReason", nil}, {"OwnerLoad", nil}, {"HostUtcOffset", nil}, {"Time", "5"}})
	if !reflect.DeepEqual(got, []string{"HostUtcOffset", "OwnerLoad"}) {
		t.Errorf("%v", got)
	}
	// A PC that lends no GPU does not log the GPU's values as unknown.
	fields := append([]field{{"OwnerIdleSeconds", int64(5)}, {"OwnerLoad", nil}}, noGPU()...)
	fields[3].value = false // GPUMeasurementOK
	if got := unknowns(fields); !reflect.DeepEqual(got, []string{"OwnerLoad"}) {
		t.Errorf("no GPU: %v", got)
	}
	fields[2].value, fields[3].value = int64(5), true // OwnerGPUIdleSeconds
	got = unknowns(fields)
	if !slices.Contains(got, "OwnerFullScreen") || slices.Contains(got, "OwnerGPUIdleSeconds") {
		t.Errorf("measured: %v", got)
	}
}

// What htc-wsl reports of the owner's use of the GPU flows through.
func TestTheOwnersUseOfTheGPU(t *testing.T) {
	const base = "OwnerIdleSeconds = 600\nTime = 99\n"
	gpu := func(text string) map[string]any {
		out := map[string]any{}
		for _, f := range windowsOwnerOf(t, s(base+text), true)[5:] {
			out[f.name] = f.value
		}
		return out
	}
	got := gpu("GPUMeasurementOK = True\nOwnerGPUIdleSeconds = 1834\nOwnerFullScreen = False\nGPUTotalMemoryMB = 12288\n" +
		"OwnerGPULoad = 0.07\nOwnerGPULoadPeak = 0.31\nOwnerGPUVideoLoad = 0.00\nOwnerGPUMemoryMB = 612\nFleetGPUMemoryMB = 3000\n")
	want := map[string]any{"OwnerGPUIdleSeconds": int64(1834), "GPUMeasurementOK": true, "GPUMeasurementReason": nil,
		"OwnerFullScreen": false, "OwnerGPULoad": 0.07, "OwnerGPULoadPeak": 0.31, "OwnerGPUVideoLoad": 0.0,
		"OwnerGPUMemoryMB": int64(612), "FleetGPUMemoryMB": int64(3000), "GPUTotalMemoryMB": int64(12288)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("measured: %v", got)
	}
	got = gpu("GPUMeasurementOK = False\nGPUMeasurementReason = the PC has no NVIDIA GPU\n")
	if got["GPUMeasurementOK"] != false || got["GPUMeasurementReason"] != "the PC has no NVIDIA GPU" || got["OwnerGPUIdleSeconds"] != nil {
		t.Errorf("not measured: %v", got)
	}
	for _, text := range []string{"OwnerGPUIdleSeconds = -1\nGPUMeasurementOK = true\nOwnerFullScreen = yes\n", ""} {
		got = gpu(text)
		if got["OwnerGPUIdleSeconds"] != nil || got["GPUMeasurementOK"] != nil || got["OwnerFullScreen"] != nil {
			t.Errorf("%q: %v", text, got)
		}
	}
}

func TestAFailedSampleKeepsTheLastReadingForAWhile(t *testing.T) {
	var k kept
	for _, c := range []struct {
		v    any
		now  float64
		want any
	}{
		{nil, 0, nil}, // nothing read yet
		{int64(0), 5, int64(0)},
		{nil, 10, int64(0)},
		{nil, 15, int64(0)},
		{nil, 20, nil}, // a third failure
		{int64(1), 25, int64(1)},
		{nil, 56, nil}, // too long after
		{int64(0), 60, int64(0)},
		{nil, 65, int64(0)},
	} {
		if got := k.update(c.v, c.now); got != c.want {
			t.Errorf("at %v: %v, want %v", c.now, got, c.want)
		}
	}
}

func TestAFailedDesktopKeepsItsLastIdleTime(t *testing.T) {
	readings := keptFor(nil, []int{1000})
	answer := map[int]*int64{1000: n(600)}
	ask := func(uid int) (int64, bool) {
		if answer[uid] == nil {
			return 0, false
		}
		return *answer[uid], true
	}
	if got := ownerIdle([]int{1000}, true, 90000, true, "90000", steadyDesktop(readings, 0, ask)); got != int64(600) {
		t.Errorf("read: %v", got)
	}
	answer[1000] = nil
	if got := ownerIdle([]int{1000}, true, 90000, true, "90000", steadyDesktop(readings, 5, ask)); got != int64(600) {
		t.Errorf("one failure: %v", got)
	}
	ownerIdle([]int{1000}, true, 90000, true, "90000", steadyDesktop(readings, 10, ask))
	if got := ownerIdle([]int{1000}, true, 90000, true, "90000", steadyDesktop(readings, 15, ask)); got != int64(0) {
		t.Errorf("three failures: %v, want 0, in use", got)
	}
	if got := keptFor(readings, []int{1001}); len(got) != 1 || got[1001] == nil {
		t.Errorf("kept %v", got)
	}
}
