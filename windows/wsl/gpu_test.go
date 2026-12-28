package wsl

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var lent = LUID{0, 0xD1A2}

func TestLentGPU(t *testing.T) {
	nv := GPUAdapter{Name: "NVIDIA GeForce RTX 4070", VendorID: NVIDIA, LUID: lent, DedicatedMB: 12282}
	intel := GPUAdapter{Name: "Intel(R) UHD Graphics 770", VendorID: 0x8086, LUID: LUID{0, 0xE000}}
	basic := GPUAdapter{Name: "Microsoft Basic Render Driver", VendorID: 0x1414, LUID: LUID{0, 0xF000}, Software: true}
	for _, c := range []struct {
		name     string
		adapters []GPUAdapter
		want     LUID
		problem  string
	}{
		{"none", nil, LUID{}, NoGPU},
		{"Intel only", []GPUAdapter{intel, basic}, LUID{}, NoGPU},
		{"one beside Intel", []GPUAdapter{intel, nv, basic}, lent, ""},
		{"listed twice", []GPUAdapter{nv, nv}, lent, ""},
		{"two", []GPUAdapter{nv, {VendorID: NVIDIA, LUID: LUID{0, 0xD1A3}}}, LUID{}, "2 NVIDIA GPUs"},
		{"NVIDIA's software adapter", []GPUAdapter{{VendorID: NVIDIA, LUID: LUID{0, 1}, Software: true}}, LUID{}, NoGPU},
	} {
		a, problem := LentGPU(c.adapters)
		if a.LUID != c.want || !strings.Contains(problem, c.problem) || (c.problem == "") != (problem == "") {
			t.Errorf("%s: %+v %q", c.name, a, problem)
		}
	}
}

func TestParseGPUInstances(t *testing.T) {
	for name, want := range map[string]EngineInstance{
		"pid_1234_luid_0x00000000_0x0000D1A2_phys_0_eng_3_engtype_VideoDecode":   {1234, lent, 0, 3, "VideoDecode"},
		"pid_8_luid_0x00000001_0x0000d1a2_phys_1_eng_12_engtype_3D":              {8, LUID{1, 0xD1A2}, 1, 12, "3D"},
		"pid_9_luid_0x00000000_0x0000D1A2_phys_0_eng_0_engtype_GDI Render":       {9, lent, 0, 0, "GDI Render"},
		"pid_9_luid_0x00000000_0x0000D1A2_phys_0_eng_5_engtype_Compute_0":        {9, lent, 0, 5, "Compute_0"},
		"pid_9_luid_0x00000000_0x0000D1A2_phys_0_eng_5_engtype_High Priority 3D": {9, lent, 0, 5, "High Priority 3D"},
		"pid_9_luid_0x00000000_0x0000D1A2_phys_0_eng_7_engtype_Cuda#1":           {9, lent, 0, 7, "Cuda"},
	} {
		got, ok := ParseEngineInstance(name)
		if !ok || got != want {
			t.Errorf("%q: %+v %v", name, got, ok)
		}
	}
	for _, name := range []string{
		"", "pid_1234_luid_0x00000000_0x0000D1A2_phys_0_eng_3", "pid_1234_luid_0x00000000_0x0000D1A2_phys_0",
		"pid_x_luid_0x00000000_0x0000D1A2_phys_0_eng_3_engtype_3D", "pid_99999999999_luid_0x0_0x1_phys_0_eng_3_engtype_3D",
		"luid_0x00000000_0x0000D1A2_phys_0", "pid_1_luid_0x000000000_0x1_phys_0_eng_0_engtype_3D", "_Total",
	} {
		if got, ok := ParseEngineInstance(name); ok {
			t.Errorf("%q: %+v", name, got)
		}
	}
	if got, ok := ParseMemoryInstance("pid_4321_luid_0x00000000_0x0000D1A2_phys_0"); !ok || got != (MemoryInstance{4321, lent, 0}) {
		t.Errorf("memory: %+v %v", got, ok)
	}
	for _, name := range []string{"luid_0x00000000_0x0000D1A2_phys_0", "pid_1_luid_0x0_0x1_phys_0_eng_0_engtype_3D", "pid_1_luid_0x0_0x1"} {
		if got, ok := ParseMemoryInstance(name); ok {
			t.Errorf("%q: %+v", name, got)
		}
	}
	for kind, video := range map[string]bool{"VideoDecode": true, "VideoEncode": true, "Video Processing": true,
		"Video Codec 0": true, "JPEG Decode": true, "3D": false, "Copy": false, "Compute_0": false, "Cuda": false,
		"GDI Render": false, "Security": false} {
		if VideoEngine(kind) != video {
			t.Errorf("%q: video %v", kind, !video)
		}
	}
}

func engine(pid int, luid string, eng int, kind string, pct float64) CounterValue {
	return CounterValue{Instance: "pid_" + strconv.Itoa(pid) + "_luid_" + luid + "_phys_0_eng_" + strconv.Itoa(eng) + "_engtype_" + kind, Value: pct}
}

func memory(pid int, luid string, mb float64) CounterValue {
	return CounterValue{Instance: "pid_" + strconv.Itoa(pid) + "_luid_" + luid + "_phys_0", Value: mb * (1 << 20)}
}

const (
	nvLUID    = "0x00000000_0x0000D1A2"
	intelLUID = "0x00000000_0x0000E000"
)

func TestMeasureGPU(t *testing.T) {
	ours := map[uint32]bool{200: true, 201: true}
	names := map[uint32]string{10: "dwm.exe", 11: "Explorer.EXE", 20: "game.exe", 21: "chrome.exe", 200: "vmwp.exe",
		201: "vmmemWSL", 300: "vmmemWSL"}
	s := GPUSample{
		Engines: []CounterValue{
			engine(20, nvLUID, 0, "3D", 30), // two processes on one engine add up
			engine(21, nvLUID, 0, "3D", 15),
			engine(10, nvLUID, 0, "3D", 4),
			engine(21, nvLUID, 1, "Copy", 20),        // another engine: the busiest counts
			engine(21, nvLUID, 3, "VideoDecode", 40), // video, apart
			engine(201, nvLUID, 5, "Compute_0", 90),  // the jobs'
			engine(300, nvLUID, 5, "Compute_0", 5),   // the owner's own WSL: theirs
			engine(20, intelLUID, 0, "3D", 100),      // another adapter
			engine(21, nvLUID, 2, "3D", math.NaN()),
			engine(21, nvLUID, 2, "3D", -1),
			engine(21, nvLUID, 2, "3D", 5000),
			{Instance: "garbage", Value: 50},
		},
		Memory: []CounterValue{
			memory(10, nvLUID, 600), // the desktop's
			memory(11, nvLUID, 150), //
			memory(20, nvLUID, 900),
			memory(300, nvLUID, 200),
			memory(201, nvLUID, 3000),
			memory(20, intelLUID, 5000),
			{Instance: "pid_21_luid_" + nvLUID + "_phys_0", Value: math.Inf(1)},
		},
	}
	u := MeasureGPU(s, lent, ours, names)
	want := GPUUse{OwnerLoad: 0.49, OwnerEngine: "3D", OwnerVideoLoad: 0.40, FleetLoad: 0.90, OwnerMemoryMB: 1100,
		FleetMemoryMB: 3000}
	if math.Abs(u.OwnerLoad-want.OwnerLoad) > 1e-9 {
		t.Errorf("load %v", u.OwnerLoad)
	}
	u.OwnerLoad = want.OwnerLoad
	if u != want {
		t.Errorf("use = %+v, want %+v", u, want)
	}

	// Spill over 100% is clamped; so is the sum.
	s = GPUSample{Engines: []CounterValue{engine(20, nvLUID, 0, "3D", 120), engine(21, nvLUID, 0, "3D", 70),
		engine(201, nvLUID, 0, "3D", 150)}}
	if u := MeasureGPU(s, lent, ours, names); u.OwnerLoad != 1 || u.FleetLoad != 1 {
		t.Errorf("clamped: %+v", u)
	}
	// An idle GPU has no instances at all.
	if u := MeasureGPU(GPUSample{}, lent, ours, names); u != (GPUUse{}) {
		t.Errorf("idle: %+v", u)
	}
	// Without htc-fleet's processes, everything is the owner's.
	s = GPUSample{Engines: []CounterValue{engine(201, nvLUID, 5, "Compute_0", 90)}}
	if u := MeasureGPU(s, lent, nil, names); u.OwnerLoad != 0.9 || u.FleetLoad != 0 {
		t.Errorf("not ours: %+v", u)
	}

}

func TestUnknownLUIDs(t *testing.T) {
	npu, fresh := LUID{0, 0xD1A9}, LUID{0, 0xD1AA}
	adapters := []GPUAdapter{{LUID: lent}, {LUID: LUID{0, 0xE000}}}
	s := GPUSample{Engines: []CounterValue{engine(1, nvLUID, 0, "3D", 1), engine(1, "0x00000000_0x0000D1A9", 0, "Compute", 1),
		engine(2, "0x00000000_0x0000D1A9", 0, "Compute", 1), {Instance: "garbage"}},
		Memory: []CounterValue{memory(1, intelLUID, 1), memory(1, "0x00000000_0x0000D1AA", 1)}}
	if got := UnknownLUIDs(s, adapters, nil); !slices.Equal(got, []LUID{npu, fresh}) {
		t.Errorf("unknown: %v", got)
	}
	// An NPU that DXGI does not list is looked for once.
	if got := UnknownLUIDs(s, adapters, map[LUID]bool{npu: true}); !slices.Equal(got, []LUID{fresh}) {
		t.Errorf("past the ignored: %v", got)
	}
	if got := UnknownLUIDs(s, append(adapters, GPUAdapter{LUID: fresh}), map[LUID]bool{npu: true}); got != nil {
		t.Errorf("all known: %v", got)
	}
}

func TestCheckGPUSample(t *testing.T) {
	desktop := []CounterValue{engine(10, intelLUID, 0, "3D", 1), engine(10, intelLUID, 1, "Copy", 0),
		engine(10, intelLUID, 2, "VideoDecode", 0)}
	for _, c := range []struct {
		name string
		s    GPUSample
		want string
	}{
		{"the desktop on another GPU", GPUSample{Engines: desktop, Memory: []CounterValue{memory(10, intelLUID, 100)}}, ""},
		{"one name in four", GPUSample{Engines: append(slices.Clone(desktop), CounterValue{Instance: "new_format_1"})}, ""},
		{"one value in four", GPUSample{Engines: desktop, Unreadable: 1}, ""},
		{"nothing", GPUSample{}, "no engine"},
		{"only memory", GPUSample{Memory: []CounterValue{memory(10, nvLUID, 100)}}, "no engine"},
		{"names that do not parse", GPUSample{Engines: []CounterValue{{Instance: "engine_0_luid_0x0_0xD1A2"}}}, "no engine"},
		{"many names", GPUSample{Engines: desktop, Memory: []CounterValue{{Instance: "a"}, {Instance: "b"}}}, "2 of 5"},
		{"many values", GPUSample{Engines: desktop, Unreadable: 2}, "2 of 5"},
	} {
		if got := CheckGPUSample(c.s); !strings.Contains(got, c.want) || (c.want == "") != (got == "") {
			t.Errorf("%s: %q", c.name, got)
		}
	}

	var check GPUSampleCheck
	good, bad := GPUSample{Engines: desktop}, GPUSample{}
	for i, c := range []struct {
		s       GPUSample
		problem bool
		use     bool
	}{
		{good, false, true},
		{bad, true, false}, // skipped: it may be a process that just started
		{bad, true, false},
		{good, false, true},
		{bad, true, false},
		{bad, true, false},
		{bad, true, true}, // three in a row are a problem
		{bad, true, true},
		{good, false, true},
	} {
		problem, use := check.Check(c.s)
		if (problem != "") != c.problem || use != c.use {
			t.Errorf("%d: %q %v", i, problem, use)
		}
	}
}

func TestFullScreen(t *testing.T) {
	// QUNS_NOT_PRESENT, BUSY, RUNNING_D3D_FULL_SCREEN, PRESENTATION_MODE,
	// ACCEPTS_NOTIFICATIONS, QUIET_TIME, APP
	for state, want := range map[uint32]bool{1: false, 2: true, 3: true, 4: true, 5: false, 6: false, 7: false} {
		if FullScreenState(state) != want {
			t.Errorf("QUERY_USER_NOTIFICATION_STATE %d: %v", state, !want)
		}
	}
	quiet := Session{ID: 2, User: "alice", FullScreenKnown: true}
	game := Session{ID: 3, User: "bob", FullScreen: true, FullScreenKnown: true}
	silent := Session{ID: 4, User: "carol"}
	for _, c := range []struct {
		name     string
		sessions []Session
		on       bool
		problem  string
	}{
		{"nobody", nil, false, ""},
		{"quiet", []Session{quiet}, false, ""},
		{"a game", []Session{quiet, game}, true, ""},
		{"a session that does not say", []Session{quiet, silent}, false, "carol"},
		{"locked", []Session{{ID: 4, User: "carol", Locked: true}, {ID: 5, Disconnected: true, FullScreen: true, FullScreenKnown: true}}, false, ""},
	} {
		on, problem := FullScreen(c.sessions)
		if on != c.on || !strings.Contains(problem, c.problem) || (c.problem == "") != (problem == "") {
			t.Errorf("%s: %v %q", c.name, on, problem)
		}
	}
}

// meterRun feeds a meter one observation every 2 s.
type meterRun struct {
	t   *testing.T
	m   *GPUMeter
	now time.Time
}

func newMeterRun(t *testing.T) *meterRun {
	start := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	m := NewGPUMeter(start)
	m.SetTotalMemory(12288)
	return &meterRun{t: t, m: m, now: start}
}

func (r *meterRun) feed(d time.Duration, o GPUObservation) {
	for end := r.now.Add(d); r.now.Before(end); {
		r.now = r.now.Add(2 * time.Second)
		o.Now = r.now
		r.m.Observe(o)
	}
}

func (r *meterRun) idle() int { return r.m.GPU(r.now).IdleSeconds }

var quiet = GPUObservation{Use: GPUUse{OwnerLoad: 0.02, OwnerMemoryMB: 300}}

func load(l float64) GPUObservation { return GPUObservation{Use: GPUUse{OwnerLoad: l}} }

// What counts as heavy use, after 10 quiet minutes. The idle time counts
// from the service's start.
func TestGPUMeterHeavy(t *testing.T) {
	r := newMeterRun(t)
	if g := r.m.GPU(r.now); g.OK || g.IdleSeconds != 0 || !g.Lent {
		t.Errorf("before any sample: %+v", g)
	}
	r.feed(10*time.Minute, quiet)
	if g := r.m.GPU(r.now); !g.OK || g.IdleSeconds != 600 || math.Abs(g.Load-0.02) > 1e-9 || g.MemoryMB != 300 || g.TotalMemoryMB != 12288 {
		t.Errorf("quiet: %+v", g)
	}

	for _, c := range []struct {
		name  string
		obs   []GPUObservation // each once, after 10 quiet minutes
		heavy bool
	}{
		{"one fast sample", []GPUObservation{load(0.9)}, false},
		{"two fast samples", []GPUObservation{load(0.3), load(0.3)}, true},
		{"fast, then not", []GPUObservation{load(0.3), load(0.2), load(0.3)}, false},
		{"just under", []GPUObservation{load(0.24), load(0.24)}, false},
		{"memory", []GPUObservation{{Use: GPUUse{OwnerMemoryMB: 1843}}}, true}, // 15% of 12 GB
		{"memory under", []GPUObservation{{Use: GPUUse{OwnerMemoryMB: 1800}}}, false},
		{"full screen", []GPUObservation{{FullScreen: true}}, true},
		{"video", []GPUObservation{{Use: GPUUse{OwnerVideoLoad: 1}}}, false},
		{"the jobs", []GPUObservation{{Use: GPUUse{FleetLoad: 1, FleetMemoryMB: 11000}}}, false},
		{"doubt", []GPUObservation{{Problem: "the counters are missing"}}, true},
	} {
		r := newMeterRun(t)
		r.feed(10*time.Minute, quiet)
		for _, o := range c.obs {
			r.feed(2*time.Second, o)
		}
		if r.m.Heavy() != c.heavy || (r.idle() == 0) != c.heavy {
			t.Errorf("%s: heavy %v, idle %d", c.name, r.m.Heavy(), r.idle())
		}
	}

}

// The mean over a minute: 12% steady is heavy once the mean reaches 10%.
func TestGPUMeterMean(t *testing.T) {
	r := newMeterRun(t)
	r.feed(10*time.Minute, load(0))
	r.feed(48*time.Second, load(0.12))
	if r.m.Heavy() {
		t.Errorf("mean of 48 s at 12%% and 12 s at 0: heavy")
	}
	r.feed(4*time.Second, load(0.12))
	if !r.m.Heavy() {
		t.Error("mean of 52 s at 12%: not heavy")
	}

}

// Heavy use ends after 2 minutes below half of each threshold, then the idle
// time counts.
func TestGPUMeterCalm(t *testing.T) {
	r := newMeterRun(t)
	r.feed(time.Minute, load(0.5))
	if !r.m.Heavy() {
		t.Fatal("a game is not heavy")
	}
	r.feed(90*time.Second, load(0.11)) // under the threshold, over half of it
	if !r.m.Heavy() {
		t.Error("ended above half the threshold")
	}
	r.feed(60*time.Second, load(0.01)) // the mean is still above half
	if !r.m.Heavy() {
		t.Error("ended while the mean was above half")
	}
	r.feed(2*time.Minute, load(0.01))
	if r.m.Heavy() || r.idle() != 0 && r.idle() > 60 {
		t.Errorf("after 2 calm minutes: heavy %v, idle %d", r.m.Heavy(), r.idle())
	}
	r.feed(10*time.Minute, load(0.01))
	if i := r.idle(); i < 600 || i > 700 {
		t.Errorf("idle %d", i)
	}

	// Loading screens do not end a game's heavy use.
	r = newMeterRun(t)
	r.feed(time.Minute, load(0.6))
	for range 5 {
		r.feed(80*time.Second, load(0.05))
		r.feed(6*time.Second, load(0.6))
	}
	if !r.m.Heavy() {
		t.Error("a game with loading screens ended")
	}

}

// Doubt counts as use, forgets the samples, and is reported.
func TestGPUMeterDoubt(t *testing.T) {
	r := newMeterRun(t)
	r.feed(10*time.Minute, quiet)
	r.feed(2*time.Second, GPUObservation{Problem: "htc-fleet's machine is not known"})
	g := r.m.GPU(r.now)
	if g.OK || g.Reason != "htc-fleet's machine is not known" || g.IdleSeconds != 0 || g.Measured {
		t.Errorf("doubt: %+v", g)
	}
	r.feed(118*time.Second, quiet)
	if g := r.m.GPU(r.now); !g.OK || g.IdleSeconds != 0 {
		t.Errorf("after doubt: %+v", g)
	}
	r.feed(time.Minute, quiet)
	if i := r.idle(); i < 58 || i > 62 {
		t.Errorf("idle after doubt %d", i)
	}
	// A sampler that stopped is doubt too.
	if g := r.m.GPU(r.now.Add(time.Minute)); g.OK || !strings.Contains(g.Reason, "last measured") || g.IdleSeconds != 0 {
		t.Errorf("stale: %+v", g)
	}

}

// The peak and its engine, the video load and the memory threshold.
func TestGPUMeterValues(t *testing.T) {
	r := newMeterRun(t)
	r.feed(time.Minute, GPUObservation{Use: GPUUse{OwnerLoad: 0.05, OwnerEngine: "3D", OwnerVideoLoad: 0.2}})
	r.feed(2*time.Second, GPUObservation{Use: GPUUse{OwnerLoad: 0.2, OwnerEngine: "Copy", OwnerVideoLoad: 0.2}})
	if g := r.m.GPU(r.now); g.LoadPeak != 0.2 || g.Engine != "Copy" || math.Abs(g.VideoLoad-0.2) > 1e-9 {
		t.Errorf("peak: %+v", g)
	}
	if r.m.MemoryLimitMB() != 1843 {
		t.Error(r.m.MemoryLimitMB())
	}
	r.m.SetTotalMemory(4096)
	if r.m.MemoryLimitMB() != 1024 {
		t.Error(r.m.MemoryLimitMB())
	}
}

func TestGPUReport(t *testing.T) {
	text := func(g GPU) string { return Owner{IdleSeconds: 1, Sessions: 1, GPU: g}.Report().Text() }
	base := "OwnerIdleSeconds = 1\nOwnerLoad = 0.00\nOwnerOnBattery = False\nNetworkMetered = False\nSessions = 1\n"
	for _, c := range []struct {
		g    GPU
		want string
	}{
		{GPUOff(NoGPU), "GPUMeasurementOK = False\nGPUMeasurementReason = the PC has no NVIDIA GPU\n"},
		{GPU{Lent: true, Reason: "the counters are missing", TotalMemoryMB: 12288, FullScreen: true},
			"GPUMeasurementOK = False\nGPUMeasurementReason = the counters are missing\nOwnerGPUIdleSeconds = 0\n" +
				"OwnerFullScreen = True\nGPUTotalMemoryMB = 12288\n"},
		{GPU{OK: true, Lent: true, Measured: true, IdleSeconds: 1834, TotalMemoryMB: 12288, Load: 0.07, LoadPeak: 0.31,
			VideoLoad: 0.004, MemoryMB: 612, FleetMemoryMB: 3000},
			"GPUMeasurementOK = True\nOwnerGPUIdleSeconds = 1834\nOwnerFullScreen = False\nGPUTotalMemoryMB = 12288\n" +
				"OwnerGPULoad = 0.07\nOwnerGPULoadPeak = 0.31\nOwnerGPUVideoLoad = 0.00\nOwnerGPUMemoryMB = 612\n" +
				"FleetGPUMemoryMB = 3000\n"},
	} {
		if got := text(c.g); got != base+c.want {
			t.Errorf("%+v:\n%s", c.g, got)
		}
	}
}
