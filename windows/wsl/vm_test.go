package wsl

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestFindVM(t *testing.T) {
	const (
		fleet  = "S-1-5-21-1-2-3-1001"
		owner  = "S-1-5-21-1-2-3-1000"
		ourVM  = "S-1-5-83-1-111-222-333-444"
		oldVM  = "S-1-5-83-1-9-9-9-9" // an earlier machine of ours, gone
		theirs = "S-1-5-83-1-555-666-777-888"
		box    = "S-1-5-83-1-1-2-3-4" // Windows Sandbox
		system = "S-1-5-18"
	)
	disk := []string{system, "S-1-5-32-544", fleet, ourVM, oldVM}
	base := []Process{
		{PID: 4, Name: "System", User: system},
		{PID: 100, Name: "vmcompute.exe", User: system},
		{PID: 101, Name: "wslservice.exe", User: system},
		{PID: 200, Name: "vmwp.exe", User: ourVM},
		{PID: 201, Name: "vmmemWSL", User: ourVM},
		{PID: 210, Name: "wsl.exe", User: fleet},
		{PID: 211, Name: "wslhost.exe", User: fleet},
		{PID: 300, Name: "vmwp.exe", User: theirs}, // the owner's WSL, and the next two
		{PID: 301, Name: "vmmemWSL", User: theirs},
		{PID: 302, Name: "wsl.exe", User: owner},
		{PID: 400, Name: "vmwp.exe", User: box}, // Windows Sandbox, and the next
		{PID: 401, Name: "vmmem", User: box},
		{PID: 500, Name: "game.exe", User: owner},
		{PID: 501, Name: "explorer.exe", User: owner},
	}
	pids := func(vm OurVM) []uint32 { return slices.Sorted(maps.Keys(vm.PIDs)) }
	if vm := FindVM(base, disk, fleet); vm.Problem != "" ||
		!slices.Equal(pids(vm), []uint32{100, 101, 200, 201, 210, 211}) {
		t.Errorf("ours among others: %v %q", pids(vm), vm.Problem)
	}

	// The memory process may not show the account; its parent is the worker.
	byParent := slices.Clone(base)
	byParent[4] = Process{PID: 201, Parent: 200, Name: "vmmemWSL"}
	byParent[8] = Process{PID: 301, Parent: 300, Name: "vmmemWSL"}
	if vm := FindVM(byParent, disk, fleet); vm.Problem != "" || !vm.PIDs[201] || vm.PIDs[301] {
		t.Errorf("by parent: %v %q", pids(vm), vm.Problem)
	}

	// What cannot be told is a problem, never a guess by name.
	for _, c := range []struct {
		name  string
		procs []Process
		disk  []string
		want  string
	}{
		{"no machine on the disk", base, []string{system, fleet}, "no virtual machine"},
		{"our machine has stopped", base, []string{fleet, oldVM}, "worker process"},
		{"the worker's account cannot be read", func() []Process {
			p := slices.Clone(base)
			p[3].User, p[4].User = "", ""
			return p
		}(), disk, "worker process"},
		{"no memory process", slices.Delete(slices.Clone(base), 4, 5), disk, "memory process"},
		{"another memory process's parent", func() []Process {
			p := slices.Clone(byParent)
			p[4].Parent = 300
			return p
		}(), disk, "memory process"},
	} {
		vm := FindVM(c.procs, c.disk, fleet)
		if !strings.Contains(vm.Problem, c.want) {
			t.Errorf("%s: %q", c.name, vm.Problem)
		}
		for _, p := range []uint32{300, 301, 302, 400, 401, 500} {
			if vm.PIDs[p] {
				t.Errorf("%s: %d counts as ours", c.name, p)
			}
		}
		if slices.Contains(vm.ByName, 500) || !slices.Contains(vm.ByName, 300) || !slices.Contains(vm.ByName, 101) {
			t.Errorf("%s: by name %v", c.name, vm.ByName)
		}
	}
	if vm := FindVM(base, disk, fleet); vm.ByName != nil {
		t.Errorf("by name, though found: %v", vm.ByName)
	}

	// A machine that restarted: the new one has access, the old is gone.
	restarted := slices.Clone(base)
	restarted[3].User, restarted[4].User = oldVM, oldVM
	if vm := FindVM(restarted, disk, fleet); vm.Problem != "" || !vm.PIDs[200] {
		t.Errorf("restarted: %v %q", pids(vm), vm.Problem)
	}
	// SIDs as Windows writes them may differ in case.
	lower := slices.Clone(base)
	lower[3].User = strings.ToLower(ourVM)
	if vm := FindVM(lower, disk, strings.ToLower(fleet)); vm.Problem != "" || !vm.PIDs[200] || !vm.PIDs[210] {
		t.Errorf("case: %v %q", pids(vm), vm.Problem)
	}
}
