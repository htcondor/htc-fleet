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

package evict

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestDaemonsAreSparedAndTheStarterGoesFirst(t *testing.T) {
	names := map[int]string{1: "ep", 11: "condor_startd", 12: "curl_plugin", 13: "condor_starter", 14: "condor_master",
		15: "evict", 16: "skopeo"}
	var comms []string
	for pid := range names {
		comms = append(comms, fmt.Sprintf("/proc/%d/comm", pid))
	}
	slices.Sort(comms)
	name := func(path string) string {
		pid, _ := strconv.Atoi(strings.Split(path, "/")[2])
		return names[pid] + "\n"
	}
	var killed []int
	was := kill
	kill = func(pid int) error { killed = append(killed, pid); return nil }
	defer func() { kill = was }()
	if n := killEach(victims(comms, name, 99)); n != 3 {
		t.Errorf("killed %d, want 3", n)
	}
	if !slices.Equal(killed, []int{13, 12, 16}) {
		t.Errorf("killed %v, want [13 12 16]", killed)
	}
}

func TestOnlyWhatWasKilledCounts(t *testing.T) {
	was := kill
	kill = func(pid int) error {
		if pid == 2 {
			return os.ErrProcessDone
		}
		return nil
	}
	defer func() { kill = was }()
	if n := killEach([]int{2, 3}); n != 1 {
		t.Errorf("killed %d, want 1", n)
	}
}

func TestThisProcessIsSpared(t *testing.T) {
	got := victims([]string{"/proc/7/comm", "/proc/8/comm", "/proc/9/comm"}, func(p string) string {
		if p == "/proc/9/comm" {
			return ""
		}
		return "evict-me"
	}, 8)
	if !slices.Equal(got, []int{7}) {
		t.Errorf("victims %v, want [7]", got)
	}
}

func TestContainersGoThroughTheirCommonCgroup(t *testing.T) {
	was := jobs
	jobs = filepath.Join(t.TempDir(), "htc-jobs.slice")
	defer func() { jobs = was }()
	if killed, err := KillContainers(); killed || err != nil {
		t.Errorf("killed the containers of a cgroup that is not there: %v", err)
	}
	if err := os.Mkdir(jobs, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(jobs, "cgroup.kill"), "")
	if killed, err := KillContainers(); !killed || err != nil {
		t.Errorf("did not kill the containers: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(jobs, "cgroup.kill")); err != nil || string(b) != "1" {
		t.Errorf("cgroup.kill = %q, %v", b, err)
	}
}

func TestWithoutCgroupKillTheContainersGetNoMemory(t *testing.T) {
	was := jobs
	jobs = filepath.Join(t.TempDir(), "htc-jobs.slice")
	defer func() { jobs = was }()
	for _, name := range []string{"docker-a.scope", "docker-b.scope"} {
		if err := os.MkdirAll(filepath.Join(jobs, name), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(jobs, name, "memory.max"), "max")
	}
	write(t, filepath.Join(jobs, "docker-a.scope", "memory.swap.max"), "max")
	write(t, filepath.Join(jobs, "cgroup.procs"), "")
	killed, err := KillContainers()
	if !killed || err == nil || !strings.Contains(err.Error(), "cgroup.kill") {
		t.Errorf("%v, %v", killed, err)
	}
	for _, file := range []string{"docker-a.scope/memory.max", "docker-a.scope/memory.swap.max", "docker-b.scope/memory.max"} {
		if b, err := os.ReadFile(filepath.Join(jobs, file)); err != nil || string(b) != "0" { //nolint:gosec // the test's cgroup
			t.Errorf("%s = %q, %v", file, b, err)
		}
	}
	if _, err := os.Stat(filepath.Join(jobs, "docker-b.scope", "memory.swap.max")); !os.IsNotExist(err) {
		t.Errorf("made memory.swap.max: %v", err)
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableLimitsMeanTheDefault(t *testing.T) {
	const large = 131072
	for _, c := range []struct {
		limits map[string]string
		total  int64
		want   int64
	}{
		{map[string]string{}, large, 6144},
		{map[string]string{"KILL_FREE_MB": "x"}, 262144, 6144},
		{map[string]string{"KILL_FREE_MB": "700"}, large, 700},
		{map[string]string{"KILL_FREE_MB": " 900 "}, large, 900},
		{map[string]string{"KILL_FREE_MB": "6144"}, large, 6144},
	} {
		if got := floorOf(c.limits, c.total); got != c.want {
			t.Errorf("floorOf(%v, %d) = %d, want %d", c.limits, c.total, got, c.want)
		}
	}
}

func TestTheFloorFitsASmallMachine(t *testing.T) {
	// A virtual machine of 8 GB whose limits could not be read, or were
	// set too high for it. Without KillFreeMemory, 6144 MB would kill
	// everything all the time on a PC with less free memory than that.
	for _, c := range []struct{ total, want int64 }{{8192, 512}, {3000, 256}} {
		if got := floorOf(map[string]string{}, c.total); got != c.want {
			t.Errorf("unread, %d MB: %d, want %d", c.total, got, c.want)
		}
	}
	if got := floorOf(map[string]string{"KILL_FREE_MB": "6144"}, 8192); got != 2048 {
		t.Errorf("set: %d, want 2048", got)
	}
}

func TestTheHelpersOfTheExecutionPointAreSpared(t *testing.T) {
	names := map[int]string{2: "condor_config_v", 3: "owner-probe", 4: "cache-reserve", 5: "report", 6: "docker",
		7: "condor_drain"}
	var comms []string
	for pid := range names {
		comms = append(comms, fmt.Sprintf("/proc/%d/comm", pid))
	}
	got := victims(comms, func(path string) string {
		pid, _ := strconv.Atoi(strings.Split(path, "/")[2])
		return names[pid] + "\n"
	}, 99)
	if !slices.Equal(got, []int{6}) {
		t.Errorf("victims %v, want [6]", got)
	}
}

func TestFreeMemory(t *testing.T) {
	for text, want := range map[string][2]int64{
		"MemTotal: 9216 kB\nMemAvailable:   20480 kB\n": {20, 9},
		"MemAvailable: 5\nMemTotal: 1048576 kB\n":       {0, 1024},
	} {
		if free, total, ok := memIn(text); !ok || free != want[0] || total != want[1] {
			t.Errorf("%q: %d, %d, %v", text, free, total, ok)
		}
	}
	for _, text := range []string{"MemTotal: 9 kB\n", "MemAvailable: 9 kB\n", "MemTotal: x kB\nMemAvailable: 9 kB\n"} {
		if _, _, ok := memIn(text); ok {
			t.Errorf("%q: known", text)
		}
	}
}
