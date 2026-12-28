package wsl

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// NVIDIA is NVIDIA's PCI vendor ID.
const NVIDIA = 0x10DE

// A LUID names a GPU adapter until Windows restarts or its driver does.
type LUID struct{ High, Low uint32 }

func (l LUID) String() string { return fmt.Sprintf("0x%08X_0x%08X", l.High, l.Low) }

// A GPUAdapter is one of Windows' GPU adapters, as DXGI lists it.
type GPUAdapter struct {
	Name        string
	VendorID    uint32
	LUID        LUID
	DedicatedMB int
	Software    bool // DXGI_ADAPTER_FLAG_SOFTWARE, such as the Basic Render Driver
}

// NoGPU is LentGPU's problem when the PC has no NVIDIA GPU.
const NoGPU = "the PC has no NVIDIA GPU"

// LentGPU picks the GPU that WSL lends to jobs: the PC's one NVIDIA hardware
// adapter. With several, jobs could not be told which one they get, and
// none is lent.
func LentGPU(adapters []GPUAdapter) (GPUAdapter, string) {
	var found []GPUAdapter
	for _, a := range adapters {
		if a.VendorID == NVIDIA && !a.Software && !slices.ContainsFunc(found, func(f GPUAdapter) bool { return f.LUID == a.LUID }) {
			found = append(found, a)
		}
	}
	switch len(found) {
	case 0:
		return GPUAdapter{}, NoGPU
	case 1:
		return found[0], ""
	}
	return GPUAdapter{}, fmt.Sprintf("the PC has %d NVIDIA GPUs, and only a PC with one lends it", len(found))
}

// An EngineInstance names one process's use of one engine of a GPU, in
// Windows' \GPU Engine(*) counters:
// pid_1234_luid_0x00000000_0x0000D1A2_phys_0_eng_3_engtype_VideoDecode.
type EngineInstance struct {
	PID       uint32
	LUID      LUID
	Phys, Eng int
	Type      string
}

// A MemoryInstance names one process's memory on a GPU, in Windows' \GPU
// Process Memory(*) counters: pid_1234_luid_0x00000000_0x0000D1A2_phys_0.
type MemoryInstance struct {
	PID  uint32
	LUID LUID
	Phys int
}

var (
	engineRE = regexp.MustCompile(`^pid_(\d+)_luid_0x([0-9A-Fa-f]{1,8})_0x([0-9A-Fa-f]{1,8})_phys_(\d+)_eng_(\d+)_engtype_(.+?)(?:#\d+)?$`)
	memoryRE = regexp.MustCompile(`^pid_(\d+)_luid_0x([0-9A-Fa-f]{1,8})_0x([0-9A-Fa-f]{1,8})_phys_(\d+)(?:#\d+)?$`)
)

func parseHead(m []string) (uint32, LUID, int, bool) {
	pid, err1 := strconv.ParseUint(m[1], 10, 32)
	hi, err2 := strconv.ParseUint(m[2], 16, 32)
	lo, err3 := strconv.ParseUint(m[3], 16, 32)
	phys, err4 := strconv.Atoi(m[4])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return 0, LUID{}, 0, false
	}
	return uint32(pid), LUID{uint32(hi), uint32(lo)}, phys, true
}

// ParseEngineInstance reads a \GPU Engine(*) instance's name.
func ParseEngineInstance(name string) (EngineInstance, bool) {
	m := engineRE.FindStringSubmatch(name)
	if m == nil {
		return EngineInstance{}, false
	}
	pid, luid, phys, ok := parseHead(m)
	eng, err := strconv.Atoi(m[5])
	if !ok || err != nil {
		return EngineInstance{}, false
	}
	return EngineInstance{PID: pid, LUID: luid, Phys: phys, Eng: eng, Type: m[6]}, true
}

// ParseMemoryInstance reads a \GPU Process Memory(*) instance's name.
func ParseMemoryInstance(name string) (MemoryInstance, bool) {
	m := memoryRE.FindStringSubmatch(name)
	if m == nil {
		return MemoryInstance{}, false
	}
	pid, luid, phys, ok := parseHead(m)
	if !ok {
		return MemoryInstance{}, false
	}
	return MemoryInstance{PID: pid, LUID: luid, Phys: phys}, true
}

// VideoEngine says whether an engine type decodes, encodes or processes
// video, which a person watching a video uses and a job seldom does.
func VideoEngine(kind string) bool {
	k := strings.NewReplacer(" ", "", "_", "").Replace(strings.ToLower(kind))
	return strings.HasPrefix(k, "video") || strings.Contains(k, "decode") || strings.Contains(k, "encode") ||
		strings.Contains(k, "codec")
}

// A CounterValue is one instance of a counter, as PDH formats it.
type CounterValue struct {
	Instance string
	Value    float64
}

// A GPUSample is one collection of Windows' GPU counters.
type GPUSample struct {
	Engines    []CounterValue // \GPU Engine(*)\Utilization Percentage, in percent
	Memory     []CounterValue // \GPU Process Memory(*)\Local Usage, in bytes
	Unreadable int            // instances of either that PDH had no value for
}

// GPUUse is one sample's use of the lent GPU. Loads are of the busiest
// engine, 0 to 1.
type GPUUse struct {
	OwnerLoad      float64 // engines other than video
	OwnerEngine    string  // the type of the engine of OwnerLoad
	OwnerVideoLoad float64
	FleetLoad      float64 // htc-fleet's virtual machine's, of any engine
	OwnerMemoryMB  int     // less that of dwm.exe and explorer.exe, which always hold some
	FleetMemoryMB  int
}

// desktopProcesses hold GPU memory for the desktop whether anyone uses it
// or not.
var desktopProcesses = []string{"dwm.exe", "explorer.exe"}

type engineKey struct {
	phys, eng int
}

// MeasureGPU works out the use of one adapter from a sample. Each engine's
// use is the sum over the processes that use it, at most 1; the load is the
// busiest engine's, as Task Manager shows it. ours are htc-fleet's virtual
// machine's processes, whose use is the jobs'. names are the processes'
// image names.
func MeasureGPU(s GPUSample, luid LUID, ours map[uint32]bool, names map[uint32]string) GPUUse {
	owner, fleet := map[engineKey]float64{}, map[engineKey]float64{}
	kinds := map[engineKey]string{}
	for _, c := range s.Engines {
		in, ok := ParseEngineInstance(c.Instance)
		// A process's use can pass 100% when its work spills over from the
		// last interval; much more, or less than 0, is not a measurement.
		if !ok || in.LUID != luid || math.IsNaN(c.Value) || c.Value < 0 || c.Value > 1000 {
			continue
		}
		k := engineKey{in.Phys, in.Eng}
		kinds[k] = in.Type
		if ours[in.PID] {
			fleet[k] += c.Value / 100
		} else {
			owner[k] += c.Value / 100
		}
	}
	var u GPUUse
	for k, v := range owner {
		v = min(v, 1)
		switch {
		case VideoEngine(kinds[k]):
			u.OwnerVideoLoad = max(u.OwnerVideoLoad, v)
		case v > u.OwnerLoad || u.OwnerEngine == "" || v == u.OwnerLoad && kinds[k] < u.OwnerEngine:
			u.OwnerLoad, u.OwnerEngine = v, kinds[k]
		}
	}
	for _, v := range fleet {
		u.FleetLoad = max(u.FleetLoad, min(v, 1))
	}
	var ownerBytes, fleetBytes float64
	for _, c := range s.Memory {
		in, ok := ParseMemoryInstance(c.Instance)
		if !ok || in.LUID != luid || math.IsNaN(c.Value) || math.IsInf(c.Value, 0) || c.Value < 0 {
			continue
		}
		switch {
		case ours[in.PID]:
			fleetBytes += c.Value
		case !slices.Contains(desktopProcesses, strings.ToLower(names[in.PID])):
			ownerBytes += c.Value
		}
	}
	u.OwnerMemoryMB, u.FleetMemoryMB = int(ownerBytes/(1<<20)), int(fleetBytes/(1<<20))
	return u
}

// UnknownLUIDs are the adapters in a sample that are neither among
// adapters nor in ignored: one that came, one whose LUID changed when its
// driver started again, or a compute-only adapter, such as an NPU, that
// DXGI does not list.
func UnknownLUIDs(s GPUSample, adapters []GPUAdapter, ignored map[LUID]bool) []LUID {
	var out []LUID
	add := func(l LUID) {
		if !ignored[l] && !slices.Contains(out, l) &&
			!slices.ContainsFunc(adapters, func(a GPUAdapter) bool { return a.LUID == l }) {
			out = append(out, l)
		}
	}
	for _, c := range s.Engines {
		if in, ok := ParseEngineInstance(c.Instance); ok {
			add(in.LUID)
		}
	}
	for _, c := range s.Memory {
		if in, ok := ParseMemoryInstance(c.Instance); ok {
			add(in.LUID)
		}
	}
	return out
}

// CheckGPUSample says why a sample cannot be measured: it has no engine of
// any adapter, though Windows' desktop always holds some; or more than a
// quarter of its instances have no value or a name that is not Windows'
// usual. Engines of any adapter count, since an idle GPU beside the one
// that shows the desktop has none.
func CheckGPUSample(s GPUSample) string {
	engines, bad := 0, s.Unreadable
	for _, c := range s.Engines {
		if _, ok := ParseEngineInstance(c.Instance); ok {
			engines++
		} else {
			bad++
		}
	}
	for _, c := range s.Memory {
		if _, ok := ParseMemoryInstance(c.Instance); !ok {
			bad++
		}
	}
	total := len(s.Engines) + len(s.Memory) + s.Unreadable
	switch {
	case engines == 0:
		return "Windows' GPU counters list no engine of any GPU"
	case bad*4 > total:
		return fmt.Sprintf("%d of %d of Windows' GPU counters cannot be read", bad, total)
	}
	return ""
}

// gpuDoubtfulSamples in a row that CheckGPUSample finds wrong are a problem.
// Fewer are skipped: a process that has just started to use the GPU has no
// value yet.
const gpuDoubtfulSamples = 3

// A GPUSampleCheck tells which samples to measure, and when to say instead
// that the GPU's use cannot be told.
type GPUSampleCheck struct{ doubtful int }

// Check says what is wrong with a sample, if anything, and whether to pass
// it on: a good sample to be measured, or a problem that has lasted.
func (c *GPUSampleCheck) Check(s GPUSample) (problem string, use bool) {
	if problem = CheckGPUSample(s); problem == "" {
		c.doubtful = 0
		return "", true
	}
	c.doubtful++
	return problem, c.doubtful >= gpuDoubtfulSamples
}
