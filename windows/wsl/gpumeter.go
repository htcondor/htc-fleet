package wsl

import (
	"cmp"
	"strconv"
	"time"
)

// When the owner counts as using the GPU heavily, from Windows' side.
const (
	GPUFastLoad   = 0.25 // a sample's load, twice in a row
	GPUMeanLoad   = 0.10 // the mean load over GPUWindow
	GPUMemoryMB   = 1024 // the owner's memory on the GPU, or GPUMemoryPart of the GPU's if more
	GPUMemoryPart = 0.15
	GPUWindow     = 60 * time.Second // over which the mean and the peak are taken
	GPUCalm       = 2 * time.Minute  // below half of each threshold before heavy use ends
	GPUSampleGap  = 5 * time.Second  // samples further apart are not in a row
)

// GPU is what the owner's report says of the GPU that Windows lends.
type GPU struct {
	OK     bool   // the owner's use of the GPU can be told
	Reason string // why not, when not OK
	// Lent: the PC has one NVIDIA GPU, and ZYGOTE_WSL_GPU lends it. Only then
	// are the values below reported.
	Lent bool
	// IdleSeconds since the owner last used the GPU heavily, or since the
	// service started; 0 while it cannot be told.
	IdleSeconds   int
	FullScreen    bool // a session shows a program full screen
	TotalMemoryMB int
	// Measured: the values below are known, which they are only when OK.
	Measured      bool
	Load          float64 // the mean over GPUWindow of the busiest engine but video
	LoadPeak      float64 // the highest sample over GPUWindow
	Engine        string  // the engine type of LoadPeak
	VideoLoad     float64 // the mean over GPUWindow of the busiest video engine
	FleetLoad     float64 // htc-fleet's machine's busiest engine, the last sample
	MemoryMB      int     // the owner's, but dwm.exe's and explorer.exe's
	FleetMemoryMB int
}

// GPUObservation is one round of what the service saw of the GPU.
type GPUObservation struct {
	Now        time.Time
	Use        GPUUse
	FullScreen bool
	// Problem is why the round cannot be trusted: counters missing,
	// htc-fleet's machine's processes not known, adapters that cannot be
	// told apart. Empty if it can.
	Problem string
}

type gpuPoint struct {
	at          time.Time
	load, video float64
	engine      string
}

// A GPUMeter decides from the observations whether the owner uses the GPU.
type GPUMeter struct {
	start     time.Time
	lastHeavy time.Time // when the owner last counted as using the GPU
	lastHigh  time.Time // when a signal was last above half its threshold
	heavy     bool
	points    []gpuPoint // over GPUWindow
	last      GPUObservation
	totalMB   int
	observed  bool
}

// NewGPUMeter starts a meter. Until it has seen the GPU idle for a while,
// the owner counts as having used it at start.
func NewGPUMeter(start time.Time) *GPUMeter {
	return &GPUMeter{start: start, lastHeavy: start}
}

// SetTotalMemory sets the lent GPU's memory, on which the memory threshold
// depends.
func (m *GPUMeter) SetTotalMemory(mb int) { m.totalMB = mb }

// MemoryLimitMB is the owner's memory on the GPU that counts as heavy use.
func (m *GPUMeter) MemoryLimitMB() int {
	return max(GPUMemoryMB, int(GPUMemoryPart*float64(m.totalMB)))
}

// Observe takes in one round. What cannot be trusted counts as heavy use,
// and forgets the samples so far.
func (m *GPUMeter) Observe(o GPUObservation) {
	prev := m.last
	m.last, m.observed = o, true
	if o.Problem != "" {
		m.points = nil
		m.heavy, m.lastHeavy, m.lastHigh = true, o.Now, o.Now
		return
	}
	cut := 0
	for cut < len(m.points) && o.Now.Sub(m.points[cut].at) >= GPUWindow {
		cut++
	}
	m.points = append(m.points[cut:], gpuPoint{at: o.Now, load: o.Use.OwnerLoad, video: o.Use.OwnerVideoLoad,
		engine: o.Use.OwnerEngine})
	inRow := prev.Problem == "" && !prev.Now.IsZero() && o.Now.Sub(prev.Now) <= GPUSampleGap
	mean, _, _, _ := m.window()
	limit := m.MemoryLimitMB()
	heavy := o.Use.OwnerLoad >= GPUFastLoad && inRow && prev.Use.OwnerLoad >= GPUFastLoad ||
		mean >= GPUMeanLoad || o.Use.OwnerMemoryMB >= limit || o.FullScreen
	high := o.Use.OwnerLoad >= GPUFastLoad/2 || mean >= GPUMeanLoad/2 || 2*o.Use.OwnerMemoryMB >= limit || o.FullScreen
	if heavy || high {
		m.lastHigh = o.Now
	}
	if heavy {
		m.heavy = true
	} else if m.heavy && o.Now.Sub(m.lastHigh) >= GPUCalm {
		m.heavy = false
	}
	if m.heavy {
		m.lastHeavy = o.Now
	}
}

// window is the mean load, peak, the peak's engine and the mean video load
// over the samples kept.
func (m *GPUMeter) window() (mean, peak float64, engine string, video float64) {
	if len(m.points) == 0 {
		return 0, 0, "", 0
	}
	peak = -1
	for _, p := range m.points {
		mean += p.load
		video += p.video
		if p.load > peak {
			peak, engine = p.load, p.engine
		}
	}
	n := float64(len(m.points))
	return mean / n, peak, engine, video / n
}

// Heavy says whether the owner uses the GPU heavily now.
func (m *GPUMeter) Heavy() bool { return m.heavy }

// GPU is the meter's report at a time, for a lent GPU.
func (m *GPUMeter) GPU(now time.Time) GPU {
	g := GPU{Lent: true, OK: true, TotalMemoryMB: m.totalMB, FullScreen: m.last.FullScreen,
		IdleSeconds: max(0, int(now.Sub(m.lastHeavy)/time.Second))}
	switch {
	case !m.observed:
		g.OK, g.Reason = false, "the GPU has not been measured yet"
	case m.last.Problem != "":
		g.OK, g.Reason = false, m.last.Problem
	case now.Sub(m.last.Now) > 3*GPUSampleGap:
		g.OK, g.Reason = false, "the GPU was last measured "+strconv.Itoa(int(now.Sub(m.last.Now)/time.Second))+" s ago"
	}
	if !g.OK {
		g.IdleSeconds = 0
		return g
	}
	g.Measured = true
	g.Load, g.LoadPeak, g.Engine, g.VideoLoad = m.window()
	g.FleetLoad, g.MemoryMB, g.FleetMemoryMB = m.last.Use.FleetLoad, m.last.Use.OwnerMemoryMB, m.last.Use.FleetMemoryMB
	return g
}

// GPUOff is the report when no GPU is lent, and why.
func GPUOff(why string) GPU { return GPU{Reason: why} }

// add puts the GPU's values in the owner's report.
func (g GPU) add(r *Report) {
	r.Set("GPUMeasurementOK", titleBool(g.OK))
	if !g.OK {
		r.Set("GPUMeasurementReason", cmp.Or(g.Reason, "the GPU is not measured"))
	}
	if !g.Lent {
		return
	}
	r.Set("OwnerGPUIdleSeconds", strconv.Itoa(g.IdleSeconds))
	r.Set("OwnerFullScreen", titleBool(g.FullScreen))
	r.Set("GPUTotalMemoryMB", strconv.Itoa(g.TotalMemoryMB))
	if !g.Measured {
		return
	}
	load := func(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
	r.Set("OwnerGPULoad", load(g.Load))
	r.Set("OwnerGPULoadPeak", load(g.LoadPeak))
	r.Set("OwnerGPUVideoLoad", load(g.VideoLoad))
	r.Set("OwnerGPUMemoryMB", strconv.Itoa(g.MemoryMB))
	r.Set("FleetGPUMemoryMB", strconv.Itoa(g.FleetMemoryMB))
}
