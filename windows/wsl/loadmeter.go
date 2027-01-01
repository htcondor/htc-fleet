package wsl

import "time"

// The owner's processor load is the mean over LoadWindow, as on Linux, and
// unknown until the readings kept span LoadSettle.
const (
	LoadWindow = 60 * time.Second
	LoadSettle = 10 * time.Second
)

// CPUReading is one reading of Windows' processor times, in 100 ns.
type CPUReading struct {
	Now  time.Time
	Busy uint64            // all processors' busy time since Windows started
	VM   map[uint32]uint64 // the processor time of each of htc-fleet's machine's processes
}

// loadStep is the owner's processor time between two readings.
type loadStep struct {
	from  time.Time
	owner float64 // 100 ns; a step may be a little below 0
}

// A LoadMeter averages the owner's processor load over LoadWindow.
type LoadMeter struct {
	last  CPUReading
	steps []loadStep // over LoadWindow, oldest first
}

// Observe takes in a reading and returns the owner's load: how many
// processors Windows kept busy outside htc-fleet's machine, on average, over
// the last LoadWindow. It is -1 until the readings kept span LoadSettle.
//
// Each step between two readings counts a process of the machine only if
// both readings have it, so a process that starts adds only its time since
// it was first seen, and one that ends only leaves its last step to the
// owner. A busy time that goes back, or a clock that does not move forward,
// starts over.
func (m *LoadMeter) Observe(r CPUReading) float64 {
	last := m.last
	m.last = r
	if last.Now.IsZero() || r.Busy < last.Busy || !r.Now.After(last.Now) {
		m.steps = nil
		return -1
	}
	var vm uint64
	for pid, t := range r.VM {
		if before, ok := last.VM[pid]; ok && t >= before {
			vm += t - before
		}
	}
	m.steps = append(m.steps, loadStep{from: last.Now, owner: float64(r.Busy-last.Busy) - float64(vm)})
	cut := 0
	for cut < len(m.steps) && r.Now.Sub(m.steps[cut].from) > LoadWindow {
		cut++
	}
	m.steps = m.steps[cut:]
	if len(m.steps) == 0 {
		return -1
	}
	span := r.Now.Sub(m.steps[0].from)
	if span < LoadSettle {
		return -1
	}
	var owner float64
	for _, s := range m.steps {
		owner += s.owner
	}
	return max(0, owner/1e7/span.Seconds())
}

// Forget drops the readings so far, when one cannot be taken.
func (m *LoadMeter) Forget() { *m = LoadMeter{} }
