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
	"errors"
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

// daemons are what keeps running, as the kernel shortens their names: the
// daemons, and the execution point's own programs and the HTCondor tools
// they run. The startd must tell the job's access point that the job is
// gone, or it waits out a lease of 40 minutes. A program here run as
// "htc-ep NAME", not by its link, is named htc-ep.
var daemons = map[string]bool{
	"ep": true, "evict": true, "logs": true, "vpn-check": true, "htc-ep": true, "sleep": true, "condor_master": true,
	"condor_procd": true, "condor_shared_p": true, "condor_startd": true, "htc-ccb": true,
	"owner-probe": true, "cache-reserve": true, "report": true, "self-test": true,
	"condor_config_v": true, "condor_drain": true, "condor_status": true,
}

// defaultFloor is the MB of free memory below which jobs are killed, unless
// HTC_EP_KILL_FREE_MEMORY says otherwise. Without that setting, the floor is
// at most a 16th of the machine's memory, and at least leastFloor.
const (
	defaultFloor = 6144
	leastFloor   = 256
)

// mostFloor is the largest part of the machine's memory that the floor may
// be: above it, jobs would be killed while much of the memory is free.
const mostFloor = 4

// Main looks at free memory every second, and kills the jobs while there is
// too little.
func Main([]string) int {
	low := false
	for {
		free, total, ok := memoryMB()
		floor := floorOf(htcep.SavedLimits(), total)
		if ok && free < floor {
			// Again every second while memory is short, in case something
			// has just started.
			killed := killStarters()
			contained, err := KillContainers()
			if !low {
				also := ""
				if contained {
					also = " and the jobs containers"
				}
				if err != nil {
					also += fmt.Sprintf(" (%v)", err)
				}
				htcep.Log("MemoryLog", fmt.Sprintf("%d MB of memory left; killed %d processes%s (KillFreeMemory: %d MB)", free, killed, also, floor))
			}
			low = true
		} else {
			low = false
		}
		time.Sleep(time.Second)
	}
}

// memoryMB is MemAvailable and MemTotal, in MB.
func memoryMB() (free, total int64, ok bool) {
	text, _ := htcep.Read("/proc/meminfo")
	return memIn(text)
}

// memIn is MemAvailable and MemTotal in a copy of /proc/meminfo, in MB.
func memIn(text string) (free, total int64, ok bool) {
	found := map[string]int64{}
	for line := range strings.Lines(text) {
		if f := strings.Fields(line); len(f) >= 2 && (f[0] == "MemAvailable:" || f[0] == "MemTotal:") {
			kb, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil {
				return 0, 0, false
			}
			found[f[0]] = kb / 1024
		}
	}
	free, ok1 := found["MemAvailable:"]
	total, ok2 := found["MemTotal:"]
	return free, total, ok1 && ok2
}

// floorOf is the floor that the limits that ep kept give, on a machine with
// total MB of memory: evict runs nothing to find it.
func floorOf(limits map[string]string, total int64) int64 {
	floor, err := strconv.ParseInt(strings.TrimSpace(limits["KILL_FREE_MB"]), 10, 64)
	if err != nil {
		floor = min(defaultFloor, max(leastFloor, total/16))
	}
	return min(floor, total/mostFloor)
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

// KillContainers kills every job's container, and says whether there was
// one to kill, and what did not work.
//
// Before Linux 5.14 a cgroup has no cgroup.kill, and the containers'
// processes are in PID namespaces whose numbers this container does not
// see, so each container is given no memory instead: the kernel then kills
// what is in it.
func KillContainers() (bool, error) {
	if _, err := os.Stat(jobs); err != nil {
		return false, nil // without the cgroup, no job has a container
	}
	kill := writeCgroup(filepath.Join(jobs, "cgroup.kill"), "1")
	if kill == nil {
		return true, nil
	}
	starved, err := starve(jobs)
	return starved > 0, errors.Join(fmt.Errorf("cgroup.kill: %w; the containers were given no memory instead", kill), err)
}

// starve gives the cgroup of each container under a cgroup no memory, and
// says how many it gave none.
func starve(parent string) (int, error) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(parent, e.Name())
		_ = writeCgroup(filepath.Join(dir, "memory.swap.max"), "0") // or it swaps rather than dies
		if err := writeCgroup(filepath.Join(dir, "memory.max"), "0"); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// writeCgroup writes to one of a cgroup's files, which it does not make.
func writeCgroup(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0) //nolint:gosec // a cgroup's file
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}
