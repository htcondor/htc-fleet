// Package evict kills jobs at once when the machine runs out of memory.
//
// Memory that a GB10's GPU takes is not charged to a cgroup, so no limit on a
// container catches it; MemAvailable does fall. This does without Docker,
// which may be too slow by then: the starter is killed, then every job's
// container through their common cgroup.
package evict

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// jobs is the cgroup of every job's container.
var jobs = "/host/cgroup/htc-jobs.slice"

// daemons are what keeps running, as the kernel shortens their names. The
// startd must tell the job's access point that the job is gone, or it waits
// out a lease of 40 minutes. A program here run as "htc-ep NAME", not by its
// link, is named htc-ep.
var daemons = map[string]bool{
	"ep": true, "evict": true, "logs": true, "vpn-check": true, "htc-ep": true, "sleep": true, "condor_master": true,
	"condor_procd": true, "condor_shared_p": true, "condor_startd": true, "htc-ccb": true,
}

// defaultFloor is the MB of free memory below which jobs are killed, unless
// HTC_EP_KILL_FREE_MEMORY says otherwise.
const defaultFloor = 6144

// Main looks at free memory every second, and kills the jobs while there is
// too little.
func Main([]string) int {
	low := false
	for {
		free, ok := memAvailableMB()
		if ok && free < floorMB() {
			// Again every second while memory is short, in case something
			// has just started.
			killed := killStarters()
			contained := killContainers()
			if !low {
				also := ""
				if contained {
					also = " and the jobs containers"
				}
				htcep.Log("MemoryLog", fmt.Sprintf("%d MB of memory left; killed %d processes%s", free, killed, also))
			}
			low = true
		} else {
			low = false
		}
		time.Sleep(time.Second)
	}
}

// memAvailableMB is MemAvailable, in MB.
func memAvailableMB() (int64, bool) {
	text, _ := htcep.ReadText("/proc/meminfo")
	return memIn(text)
}

// memIn is MemAvailable in a copy of /proc/meminfo, in MB.
func memIn(text string) (int64, bool) {
	for _, line := range htcep.SplitLines(text) {
		if strings.HasPrefix(line, "MemAvailable:") {
			f := strings.Fields(line)
			if len(f) < 2 {
				return 0, false
			}
			kb, ok := htcep.ParseInt(f[1])
			return floorDiv(kb, 1024), ok
		}
	}
	return 0, false
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// floorMB is the MB of free memory below which jobs are killed, from what ep
// kept of the settings: evict runs nothing to find it.
func floorMB() int64 { return floorOf(htcep.SavedLimits()) }

// floorOf is the floor that limits give.
func floorOf(limits map[string]string) int64 {
	if n, ok := htcep.ParseInt(limits["KILL_FREE_MB"]); ok {
		return n
	}
	return defaultFloor
}

// victim is a process to kill, and whether it is not a starter.
type victim struct {
	notStarter bool
	pid        int
}

// victims are what HTCondor runs in this container for jobs, in the order to
// kill them: starters first, or one might report its job as finished; then
// transfers and downloads. names are each process's name, by the path of its
// comm file.
func victims(comms []string, name func(path string) string, self int) []int {
	var found []victim
	for _, path := range comms {
		n := strings.TrimSpace(name(path))
		parts := strings.Split(path, "/")
		if len(parts) < 3 {
			continue
		}
		pid, err := strconv.Atoi(parts[2])
		if err != nil {
			continue
		}
		if n != "" && !daemons[n] && pid != 1 && pid != self {
			found = append(found, victim{n != "condor_starter", pid})
		}
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].notStarter != found[j].notStarter {
			return !found[i].notStarter
		}
		return found[i].pid < found[j].pid
	})
	pids := make([]int, len(found))
	for i, v := range found {
		pids[i] = v.pid
	}
	return pids
}

// kill sends a signal to a process.
var kill = func(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }

// killStarters kills what HTCondor runs in this container for jobs, and says
// how many it killed.
func killStarters() int {
	comms, _ := filepath.Glob("/proc/[0-9]*/comm")
	name := func(path string) string {
		text, _ := htcep.ReadText(path)
		return text
	}
	return killEach(victims(comms, name, os.Getpid()))
}

// killEach kills processes, and says how many it killed.
func killEach(pids []int) int {
	killed := 0
	for _, pid := range pids {
		if kill(pid) == nil {
			killed++
		}
	}
	return killed
}

// killContainers kills every job's container, and says whether there was
// one to kill.
func killContainers() bool {
	f, err := os.OpenFile(filepath.Join(jobs, "cgroup.kill"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666) //nolint:gosec // a cgroup's file
	if err != nil {
		return false // no job has a container
	}
	_, werr := f.WriteString("1")
	cerr := f.Close()
	return werr == nil && cerr == nil
}
