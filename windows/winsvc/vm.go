//go:build windows

package winsvc

import (
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

// processLister lists Windows' processes with their token's user, which it
// keeps for each process it has seen. It asks again next time for a process
// whose user it could not read: vmwp.exe may not be open to it yet as it
// starts.
type processLister struct {
	users map[processKey]string
}

type processKey struct {
	pid, parent uint32
	name        string
}

// list takes a snapshot of the processes.
func (l *processLister) list() ([]wsl.Process, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	seen := map[processKey]string{}
	var out []wsl.Process
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		p := wsl.Process{PID: e.ProcessID, Parent: e.ParentProcessID, Name: windows.UTF16ToString(e.ExeFile[:])}
		key := processKey{p.PID, p.Parent, p.Name}
		user, ok := l.users[key]
		if !ok {
			user = processUser(p.PID)
		}
		if user != "" {
			seen[key] = user
		}
		p.User = user
		out = append(out, p)
	}
	l.users = seen
	return out, nil
}

// processUser is the SID of a process's token's user, or empty.
func processUser(pid uint32) string {
	if pid == 0 {
		return ""
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var token windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &token); err != nil {
		return ""
	}
	defer func() { _ = token.Close() }()
	u, err := token.GetTokenUser()
	if err != nil {
		return ""
	}
	return u.User.Sid.String()
}

// diskSIDs are the SIDs that the distribution's disk grants access to.
func diskSIDs(p Paths) ([]string, error) {
	sd, err := windows.GetNamedSecurityInfo(filepath.Join(p.WSL, "ext4.vhdx"), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return nil, err
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return nil, err
	}
	var out []string
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return nil, err
		}
		if ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE {
			out = append(out, (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String())
		}
	}
	return out, nil
}

// fleetSID is htc-fleet's SID.
func fleetSID() string {
	sid, _, _, err := windows.LookupSID("", wsl.Distribution)
	if err != nil {
		return ""
	}
	return sid.String()
}

// vmFinder finds htc-fleet's virtual machine's processes.
type vmFinder struct {
	p     Paths
	mu    sync.Mutex
	procs processLister
	fleet string // htc-fleet's SID, once known
}

// find returns the processes, and which of them are the virtual machine's.
func (f *vmFinder) find() ([]wsl.Process, wsl.OurVM) {
	f.mu.Lock()
	defer f.mu.Unlock()
	procs, err := f.procs.list()
	if err != nil {
		return nil, wsl.OurVM{Problem: "Windows' processes cannot be listed: " + err.Error()}
	}
	sids, err := diskSIDs(f.p)
	if err != nil {
		return procs, wsl.OurVM{Problem: "the distribution's disk cannot be read: " + err.Error()}
	}
	if f.fleet == "" {
		f.fleet = fleetSID()
	}
	return procs, wsl.FindVM(procs, sids, f.fleet)
}
