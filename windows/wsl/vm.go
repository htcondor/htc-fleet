package wsl

import (
	"slices"
	"strings"
)

// A Process is one of Windows' processes, as the service sees it.
type Process struct {
	PID, Parent uint32
	Name        string // the image's name, such as vmwp.exe
	User        string // the SID of its token's user; empty if it cannot be read
}

// VMSIDPrefix starts the SIDs of Hyper-V's virtual accounts, NT VIRTUAL
// MACHINE\<VM ID>, which a virtual machine's worker process runs as and
// which HcsGrantVmAccess adds to the files the machine may use.
const VMSIDPrefix = "S-1-5-83-1-"

// sharedProcesses serve every WSL virtual machine on the PC: their processor
// time counts as the jobs'.
var sharedProcesses = []string{"vmcompute.exe", "wslservice.exe"}

// byName, with vmmem*, are what every WSL machine's processes are named.
var byName = append([]string{"vmwp.exe", "wsl.exe", "wslhost.exe"}, sharedProcesses...)

// OurVM is what the service found of htc-fleet's own virtual machine.
type OurVM struct {
	// PIDs are its processes: the worker and memory processes of the machine
	// that may use the distribution's disk, the processes that run as
	// htc-fleet, and those that serve every WSL machine.
	PIDs map[uint32]bool
	// Problem says why the machine's processes are not known; empty if they
	// are.
	Problem string
	// ByName, only with a Problem, are the processes that WSL's machines,
	// ours or the owner's, run as: vmmem*, vmwp.exe, wsl.exe, wslhost.exe,
	// vmcompute.exe and wslservice.exe.
	ByName []uint32
}

// FindVM finds htc-fleet's virtual machine among Windows' processes. WSL
// grants each machine that it starts access to its distributions' disks
// with HcsGrantVmAccess, which adds the machine's virtual account to the
// disk's access control list: diskSIDs are the SIDs in that list. The
// machine's worker, vmwp.exe, runs as that account. Its memory process,
// vmmem or vmmemWSL, runs as that account too, or else has the worker as
// its parent. The owner's own WSL, Docker Desktop, Windows Sandbox and
// Hyper-V machines have accounts of their own, and are not ours.
func FindVM(procs []Process, diskSIDs []string, fleetSID string) OurVM {
	var vms []string
	for _, s := range diskSIDs {
		if strings.HasPrefix(strings.ToUpper(s), VMSIDPrefix) {
			vms = append(vms, strings.ToUpper(s))
		}
	}
	ours := OurVM{PIDs: map[uint32]bool{}}
	workers := map[uint32]bool{}
	for _, p := range procs {
		name := strings.ToLower(p.Name)
		switch {
		case name == "vmwp.exe" && slices.Contains(vms, strings.ToUpper(p.User)):
			workers[p.PID] = true
			ours.PIDs[p.PID] = true
		case fleetSID != "" && strings.EqualFold(p.User, fleetSID), slices.Contains(sharedProcesses, name):
			ours.PIDs[p.PID] = true
		}
	}
	memory := false
	for _, p := range procs {
		if strings.HasPrefix(strings.ToLower(p.Name), "vmmem") &&
			(slices.Contains(vms, strings.ToUpper(p.User)) || workers[p.Parent] && p.Parent != p.PID) {
			ours.PIDs[p.PID] = true
			memory = true
		}
	}
	if ours.Problem = vmProblem(len(vms), len(workers), memory); ours.Problem != "" {
		// For the processors, the names, which take the owner's machines too.
		for _, p := range procs {
			name := strings.ToLower(p.Name)
			if strings.HasPrefix(name, "vmmem") || slices.Contains(byName, name) {
				ours.ByName = append(ours.ByName, p.PID)
			}
		}
	}
	return ours
}

func vmProblem(vms, workers int, memory bool) string {
	switch {
	case vms == 0:
		return "no virtual machine has access to the distribution's disk"
	case workers == 0:
		return "the virtual machine's worker process (vmwp.exe) cannot be found"
	case !memory:
		return "the virtual machine's memory process (vmmem) cannot be found"
	}
	return ""
}
