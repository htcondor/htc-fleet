package wsl

import (
	"maps"
	"math"
	"testing"
	"time"
)

// cpuSim is a Windows PC whose processor times move as a test says, read
// every step.
type cpuSim struct {
	t    *testing.T
	m    LoadMeter
	now  time.Time
	busy uint64
	vm   map[uint32]uint64
}

func newCPUSim(t *testing.T) *cpuSim {
	s := &cpuSim{t: t, now: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), busy: 1e15,
		vm: map[uint32]uint64{4100: 1e12, 4200: 2e12, 10: 3e12}} // the processes of jobs and of 10 below, running already
	if l := s.read(); l != -1 {
		t.Fatalf("the first reading = %v", l)
	}
	return s
}

func ticks(load float64, d time.Duration) uint64 { return uint64(math.Round(load * d.Seconds() * 1e7)) }

// read takes a reading without moving anything.
func (s *cpuSim) read() float64 {
	return s.m.Observe(CPUReading{Now: s.now, Busy: s.busy, VM: maps.Clone(s.vm)})
}

// step moves the clock on by d, with the owner keeping owner processors busy
// and each of the machine's processes its load, and takes a reading. The
// machine's processes are only those in vm.
func (s *cpuSim) step(d time.Duration, owner float64, vm map[uint32]float64) float64 {
	s.now = s.now.Add(d)
	s.busy += ticks(owner, d)
	next := map[uint32]uint64{}
	for pid, load := range vm {
		next[pid] = s.vm[pid] + ticks(load, d)
		s.busy += ticks(load, d)
	}
	s.vm = next
	return s.read()
}

// steps takes n steps of 5 seconds and returns the last load.
func (s *cpuSim) steps(n int, owner float64, vm map[uint32]float64) float64 {
	l := -1.0
	for range n {
		l = s.step(5*time.Second, owner, vm)
	}
	return l
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

var jobs = map[uint32]float64{4100: 3, 4200: 0.5} // the machine's worker and memory process

func TestLoadMeterSettles(t *testing.T) {
	s := newCPUSim(t)
	if l := s.step(5*time.Second, 1, jobs); l != -1 {
		t.Errorf("load after 5 s = %v, want unknown", l)
	}
	if l := s.step(4*time.Second, 1, jobs); l != -1 {
		t.Errorf("load after 9 s = %v, want unknown", l)
	}
	if l := s.step(time.Second, 1, jobs); !near(l, 1) {
		t.Errorf("load after 10 s = %v, want 1", l)
	}
}

func TestLoadMeterSteady(t *testing.T) {
	s := newCPUSim(t)
	for i := range 40 {
		l := s.step(5*time.Second, 1.5, jobs)
		if i >= 1 && !near(l, 1.5) {
			t.Fatalf("step %d: load = %v, want 1.5", i, l)
		}
	}
	if n := len(s.m.steps); n != 12 {
		t.Errorf("%d steps kept, want a minute's 12", n)
	}
}

// What the owner probe saw on an idle PC: a short burst between quiet
// stretches. Alone, the burst is above the probe's 2.0; in the minute, it
// is not.
func TestLoadMeterSpike(t *testing.T) {
	s := newCPUSim(t)
	s.steps(11, 1, jobs)
	if l := s.step(5*time.Second, 2.8, jobs); !near(l, (11+2.8)/12) {
		t.Errorf("load with a 2.8 burst = %v, want %v", l, (11+2.8)/12)
	}
	if l := s.step(5*time.Second, 6, jobs); l >= 2 {
		t.Errorf("load with a 6 burst next = %v, want below 2", l)
	}
	// Every other step at 2.8 is not above 2 either.
	for i := range 24 {
		owner := 1.0
		if i%2 == 0 {
			owner = 2.8
		}
		if l := s.step(5*time.Second, owner, jobs); i >= 12 && l >= 2 {
			t.Errorf("step %d: load = %v, want below 2", i, l)
		}
	}
	// A minute of heavy use is.
	if l := s.steps(12, 3, jobs); !near(l, 3) {
		t.Errorf("load after a busy minute = %v, want 3", l)
	}
}

func TestLoadMeterWindow(t *testing.T) {
	s := newCPUSim(t)
	s.steps(12, 3, jobs)
	if l := s.steps(6, 0.5, jobs); !near(l, (3+0.5)/2) {
		t.Errorf("load half a minute later = %v, want %v", l, (3+0.5)/2)
	}
	if l := s.steps(6, 0.5, jobs); !near(l, 0.5) {
		t.Errorf("load a minute later = %v, want 0.5", l)
	}
	// Readings apart by more than the window start over.
	if l := s.step(LoadWindow+time.Second, 4, jobs); l != -1 {
		t.Errorf("load after a gap = %v, want unknown", l)
	}
	if l := s.steps(2, 0.25, jobs); !near(l, 0.25) {
		t.Errorf("load 10 s after a gap = %v, want 0.25", l)
	}
}

func TestLoadMeterProcessesComeAndGo(t *testing.T) {
	s := newCPUSim(t)
	s.steps(12, 1, map[uint32]float64{10: 3})
	// The machine restarts: process 10 ends, and 20 appears with a long
	// life behind it. 20 adds only what it uses from now; 10's last step is
	// the owner's.
	s.vm[20] = 50_000 * 1e7
	l := s.step(5*time.Second, 1, map[uint32]float64{20: 3})
	if want := (11*1.0 + 1 + 3) / 12; !near(l, want) {
		t.Errorf("load as the processes change = %v, want %v", l, want)
	}
	if l := s.steps(12, 1, map[uint32]float64{20: 3}); !near(l, 1) {
		t.Errorf("load a minute later = %v, want 1", l)
	}
	// A process that appears only in some readings.
	for i := range 12 {
		vm := map[uint32]float64{20: 3}
		if i%3 == 0 {
			vm[30] = 1
		}
		l = s.step(5*time.Second, 1, vm)
	}
	if l < 1 {
		t.Errorf("load with a process coming and going = %v, want at least 1", l)
	}
}

func TestLoadMeterNeverNegative(t *testing.T) {
	s := newCPUSim(t)
	s.steps(12, 0, jobs)
	// Windows counts the processes a little ahead of the processors.
	for range 12 {
		s.now = s.now.Add(5 * time.Second)
		s.busy += ticks(3, 5*time.Second)
		s.vm[4100] += ticks(3.01, 5*time.Second)
		if l := s.read(); l != 0 {
			t.Fatalf("load = %v, want 0", l)
		}
	}
}

func TestLoadMeterStartsOver(t *testing.T) {
	s := newCPUSim(t)
	s.steps(12, 4, jobs)
	// The busy time goes back.
	s.now = s.now.Add(5 * time.Second)
	s.busy = 1000
	if l := s.read(); l != -1 {
		t.Errorf("load after the busy time went back = %v, want unknown", l)
	}
	if l := s.step(5*time.Second, 0.5, jobs); l != -1 {
		t.Errorf("load 5 s later = %v, want unknown", l)
	}
	if l := s.step(5*time.Second, 0.5, jobs); !near(l, 0.5) {
		t.Errorf("load 10 s later = %v, want 0.5 without the time before", l)
	}
	// A process's time that goes back, as when its ID is reused, counts
	// for nothing in that step.
	s.steps(12, 1, jobs)
	s.now = s.now.Add(5 * time.Second)
	s.busy += ticks(1, 5*time.Second) + ticks(3.5, 5*time.Second)
	s.vm[4100] = 7
	s.vm[4200] += ticks(0.5, 5*time.Second)
	if l := s.read(); !near(l, (11*1.0+1+3)/12) {
		t.Errorf("load after a process's time went back = %v, want %v", l, (11*1.0+1+3)/12)
	}
	// A clock that does not move on.
	if l := s.read(); l != -1 {
		t.Errorf("load at the same time = %v, want unknown", l)
	}
	// A reading that cannot be taken.
	s.steps(3, 1, jobs)
	s.m.Forget()
	if l := s.step(5*time.Second, 1, jobs); l != -1 {
		t.Errorf("load after Forget = %v, want unknown", l)
	}
}
