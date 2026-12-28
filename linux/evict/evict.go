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
	"slices"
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
	text, _ := htcep.Read("/proc/meminfo")
	return memIn(text)
}

// memIn is MemAvailable in a copy of /proc/meminfo, in MB.
func memIn(text string) (int64, bool) {
	for line := range strings.Lines(text) {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemAvailable:" {
			kb, err := strconv.ParseInt(f[1], 10, 64)
			return kb / 1024, err == nil
		}
	}
	return 0, false
}

// floorMB is the MB of free memory below which jobs are killed, from what ep
// kept of the settings: evict runs nothing to find it.
func floorMB() int64 { return floorOf(htcep.SavedLimits()) }

// floorOf is the floor that limits give.
func floorOf(limits map[string]string) int64 {
	if n, err := strconv.ParseInt(strings.TrimSpace(limits["KILL_FREE_MB"]), 10, 64); err == nil {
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
	slices.SortFunc(found, func(a, b victim) int {
		if a.notStarter != b.notStarter {
			if a.notStarter {
				return 1
			}
			return -1
		}
		return a.pid - b.pid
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
		text, _ := htcep.Read(path)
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
	// Without the cgroup, no job has a container.
	return os.WriteFile(filepath.Join(jobs, "cgroup.kill"), []byte("1"), 0o666) == nil //nolint:gosec // a cgroup's file
}
