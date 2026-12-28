//go:build windows

package winsvc

import (
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

// How often the GPU's counters are read, and its adapters listed again.
const (
	gpuEvery   = 2 * time.Second
	gpuAdapter = time.Minute
	gpuRelist  = 10 * time.Second // the soonest after the last for an adapter that the counters name
)

// The counters, in English. Utilization Percentage is PDH's own rate over
// two samples, so that no unit of the raw counters must be assumed.
var gpuCounters = []string{`\GPU Engine(*)\Utilization Percentage`, `\GPU Process Memory(*)\Local Usage`}

// gpuSampler measures the owner's use of the GPU every 2 seconds while
// ZYGOTE_WSL_GPU lends it.
type gpuSampler struct {
	log     func(string, ...any)
	vm      *vmFinder
	tracker *tracker

	mu       sync.Mutex
	on       bool
	stop     chan struct{}
	done     chan struct{}
	meter    *wsl.GPUMeter
	adapters []wsl.GPUAdapter
	lent     wsl.GPUAdapter
	off      string // why no GPU is lent, if none is
	listed   time.Time
	said     string // what was last logged
	heavy    bool
	query    *pdhQuery
	fresh    bool // the query has one sample, which a rate needs two of
	check    wsl.GPUSampleCheck
	ignored  map[wsl.LUID]bool // adapters in the counters that DXGI does not list
}

// report is the GPU's part of the owner's report. It starts or stops the
// sampling as ZYGOTE_WSL_GPU says.
func (g *gpuSampler) report(lend bool, now time.Time) wsl.GPU {
	if !lend {
		g.halt()
		return wsl.GPUOff(wsl.KnobGPU + " is False")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.on {
		g.on, g.stop, g.done = true, make(chan struct{}), make(chan struct{})
		g.meter, g.listed, g.off = wsl.NewGPUMeter(now), time.Time{}, "the GPU has not been looked at yet"
		g.check, g.ignored = wsl.GPUSampleCheck{}, nil
		go g.run(g.stop, g.done)
	}
	if g.off != "" {
		return wsl.GPUOff(g.off)
	}
	return g.meter.GPU(now)
}

// halt stops the sampling, and waits for it.
func (g *gpuSampler) halt() {
	g.mu.Lock()
	on, stop, done := g.on, g.stop, g.done
	g.on = false
	g.mu.Unlock()
	if on {
		close(stop)
		<-done
	}
}

func (g *gpuSampler) run(stop, done chan struct{}) {
	defer close(done)
	t := time.NewTicker(gpuEvery)
	defer t.Stop()
	for {
		g.sample(time.Now())
		select {
		case <-stop:
			g.mu.Lock()
			g.closeQuery()
			g.mu.Unlock()
			return
		case <-t.C:
		}
	}
}

func (g *gpuSampler) closeQuery() {
	if g.query != nil {
		g.query.close()
		g.query = nil
	}
}

// listAdapters lists the adapters and picks the one to lend.
func (g *gpuSampler) listAdapters(now time.Time) {
	g.listed = now
	adapters, err := gpuAdapters()
	if err != nil {
		g.adapters, g.lent, g.off = nil, wsl.GPUAdapter{}, "the GPU adapters cannot be listed: "+err.Error()
		return
	}
	g.adapters = adapters
	lent, problem := wsl.LentGPU(adapters)
	if lent.LUID != g.lent.LUID {
		g.log("GPU adapters: %+v; lent: %s", adapters, lent.Name)
	}
	g.lent, g.off = lent, problem
	g.meter.SetTotalMemory(lent.DedicatedMB)
}

// sample reads the counters once, and passes what it found to the meter.
func (g *gpuSampler) sample(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Sub(g.listed) >= gpuAdapter {
		g.listAdapters(now)
	}
	if g.off != "" {
		// The gap is doubt: the idle clock starts again after it.
		g.closeQuery()
		g.meter.Observe(wsl.GPUObservation{Now: now, Problem: g.off})
		g.logChange(now, g.off)
		return
	}
	o, ok := g.observe(now)
	if !ok {
		return
	}
	g.meter.Observe(o)
	g.logChange(now, o.Problem)
}

// observe reads the counters, htc-fleet's machine's processes and the
// sessions. It says false for the first sample of a query.
func (g *gpuSampler) observe(now time.Time) (wsl.GPUObservation, bool) {
	o := wsl.GPUObservation{Now: now}
	if g.query == nil {
		q, err := openPDH(gpuCounters...)
		if err != nil {
			o.Problem = "the GPU's performance counters cannot be read: " + err.Error()
			return o, true
		}
		g.query, g.fresh = q, true
	}
	var s wsl.GPUSample
	var bad [2]int
	err := g.query.collect()
	if err == nil {
		s.Engines, bad[0], err = g.query.values(0)
	}
	if err == nil {
		s.Memory, bad[1], err = g.query.values(1)
	}
	s.Unreadable = bad[0] + bad[1]
	if g.fresh {
		g.fresh = false
		return o, false
	}
	if err != nil {
		g.closeQuery()
		o.Problem = "the GPU's performance counters cannot be read: " + err.Error()
		return o, true
	}
	if problem, use := g.check.Check(s); !use {
		return o, false
	} else if problem != "" {
		o.Problem = problem
		return o, true
	}
	// Only the lent adapter is measured. Another that DXGI does not list
	// may be the lent one under a new LUID, after its driver restarted;
	// one still unlisted after DXGI is asked again, such as an NPU, is
	// left alone.
	if len(wsl.UnknownLUIDs(s, g.adapters, g.ignored)) > 0 && now.Sub(g.listed) >= gpuRelist {
		g.listAdapters(now)
		if g.off != "" {
			o.Problem = g.off
			return o, true
		}
		if g.ignored == nil {
			g.ignored = map[wsl.LUID]bool{}
		}
		for _, l := range wsl.UnknownLUIDs(s, g.adapters, g.ignored) {
			g.ignored[l] = true
		}
	}
	procs, vm := g.vm.find()
	if vm.Problem != "" {
		o.Problem = "htc-fleet's virtual machine: " + vm.Problem
		return o, true
	}
	names := make(map[uint32]string, len(procs))
	for _, p := range procs {
		names[p.PID] = p.Name
	}
	var problem string
	o.FullScreen, problem = wsl.FullScreen(g.tracker.list())
	if problem != "" {
		o.Problem = problem
		return o, true
	}
	o.Use = wsl.MeasureGPU(s, g.lent.LUID, vm.PIDs, names)
	return o, true
}

// logChange logs when the GPU's measurement fails or comes back, and when
// the owner's heavy use starts or ends.
func (g *gpuSampler) logChange(now time.Time, problem string) {
	if problem != g.said {
		g.said = problem
		if problem == "" {
			g.log("the owner's use of the GPU can be told")
		} else {
			g.log("the owner's use of the GPU cannot be told: %s", problem)
		}
	}
	if heavy := g.off == "" && g.meter.Heavy(); heavy != g.heavy && problem == "" {
		g.heavy = heavy
		r := g.meter.GPU(now)
		if heavy {
			g.log("the owner uses the GPU: load %.2f, peak %.2f, %d MB, full screen %v", r.Load, r.LoadPeak, r.MemoryMB, r.FullScreen)
		} else {
			g.log("the owner has stopped using the GPU")
		}
	}
}
