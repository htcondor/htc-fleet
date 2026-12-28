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
	if killContainers() {
		t.Error("killed the containers of a cgroup that is not there")
	}
	if err := os.Mkdir(jobs, 0o755); err != nil {
		t.Fatal(err)
	}
	if !killContainers() {
		t.Error("did not kill the containers")
	}
	b, err := os.ReadFile(filepath.Join(jobs, "cgroup.kill"))
	if err != nil || string(b) != "1" {
		t.Errorf("cgroup.kill = %q, %v", b, err)
	}
}

func TestUnreadableLimitsMeanTheDefault(t *testing.T) {
	for _, c := range []struct {
		limits map[string]string
		want   int64
	}{
		{map[string]string{}, 6144},
		{map[string]string{"KILL_FREE_MB": "x"}, 6144},
		{map[string]string{"KILL_FREE_MB": "700"}, 700},
		{map[string]string{"KILL_FREE_MB": " 900 "}, 900},
	} {
		if got := floorOf(c.limits); got != c.want {
			t.Errorf("floorOf(%v) = %d, want %d", c.limits, got, c.want)
		}
	}
}

func TestFreeMemory(t *testing.T) {
	for text, want := range map[string]int64{"MemTotal: 9 kB\nMemAvailable:   20480 kB\n": 20, "MemAvailable: 5\n": 0} {
		if got, ok := memIn(text); !ok || got != want {
			t.Errorf("%q: %d, %v", text, got, ok)
		}
	}
	if _, ok := memIn("MemTotal: 9 kB\n"); ok {
		t.Error("known")
	}
}
