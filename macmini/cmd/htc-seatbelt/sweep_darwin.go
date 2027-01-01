package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/htcondor/htc-fleet/macmini/guard"
)

// adminGID is the group of the Mac's administrators.
const adminGID = 80

// proc is a process as the sweep sees it.
type proc struct {
	PID, Parent int
	RUID        int  // the real uid
	ParentRUID  int  // the real uid of the parent; -1 if it is not known
	Zombie      bool // gone, but not yet reaped
}

// facts are what the sweep must know of the machine before it may run.
type facts struct {
	Dedicated bool     // the account matched DEDICATED_EXECUTE_ACCOUNT_REGEXP
	LoggedIn  []int    // the uids of the console's owner and of those logged in
	Owners    []uint32 // the owners of htc-seatbelt and its settings
	Admin     bool     // the account is an administrator
}

// sweepRefusal says why the processes of the job's account must be left
// alone, or "". The wrapper runs as that account, so the kernel lets it
// signal no other; these keep it off an account that a person uses.
func sweepRefusal(uid int, f facts) string {
	switch {
	case !f.Dedicated:
		return "the account does not match DEDICATED_EXECUTE_ACCOUNT_REGEXP"
	case uid <= 0:
		return "the account is root"
	case slices.Contains(f.LoggedIn, uid):
		return fmt.Sprintf("uid %d is logged in", uid)
	case slices.Contains(f.Owners, uint32(uid)): //nolint:gosec // uid > 0
		return fmt.Sprintf("uid %d owns htc-seatbelt or its settings", uid)
	case f.Admin:
		return fmt.Sprintf("uid %d is an administrator", uid)
	}
	return ""
}

// victims picks from procs those that the job left: the account's, but for
// this process. It refuses all if one of them was started by another
// user's process other than launchd, such as another starter: then the
// account runs more than this job. pending counts those to look at again.
func victims(procs []proc, uid, me int) (pids []int, pending int, err error) {
	for _, p := range procs {
		switch {
		case p.PID <= 1 || p.PID == me || p.RUID != uid || p.Zombie:
		case p.Parent == 1 || p.Parent == me || p.ParentRUID == uid:
			pids = append(pids, p.PID)
		case p.ParentRUID < 0:
			pending++ // its parent is gone; launchd will be its parent
		default:
			return nil, 0, fmt.Errorf("process %d of the account was started by process %d of uid %d, so the account runs more than this job",
				p.PID, p.Parent, p.ParentRUID)
		}
	}
	return pids, pending, nil
}

// accountProcs lists the processes whose real uid is uid.
func accountProcs(uid int) ([]proc, error) {
	list, err := unix.SysctlKinfoProcSlice("kern.proc.ruid", uid)
	if err != nil {
		return nil, err
	}
	out := make([]proc, 0, len(list))
	for i := range list {
		k := &list[i]
		p := proc{PID: int(k.Proc.P_pid), Parent: int(k.Eproc.Ppid), RUID: int(k.Eproc.Pcred.P_ruid), ParentRUID: -1,
			Zombie: k.Proc.P_stat == 5} // SZOMB
		if parent, err := unix.SysctlKinfoProc("kern.proc.pid", p.Parent); err == nil && int(parent.Proc.P_pid) == p.Parent {
			p.ParentRUID = int(parent.Eproc.Pcred.P_ruid)
		}
		out = append(out, p)
	}
	return out, nil
}

// machineFacts finds out what sweepRefusal needs to know.
func machineFacts(p *plan) facts {
	f := facts{Dedicated: p.dedicated, LoggedIn: loggedIn(), Owners: p.owners, Admin: true}
	if u, err := user.LookupId(strconv.Itoa(p.uid)); err == nil {
		if groups, err := u.GroupIds(); err == nil {
			f.Admin = slices.Contains(groups, strconv.Itoa(adminGID))
		}
	}
	return f
}

// sweep ends what the job left behind: the processes of its account, and
// System V shared memory, semaphores and queues, which the sandbox lets a
// job make though not use.
func sweep(p *plan) {
	if why := sweepRefusal(p.uid, machineFacts(p)); why != "" {
		note("not cleaning up after the job: " + why)
		return
	}
	me, left := os.Getpid(), 0
	for range 100 {
		procs, err := accountProcs(p.uid)
		if err != nil {
			note("not cleaning up after the job: " + err.Error())
			return
		}
		pids, pending, err := victims(procs, p.uid, me)
		if err != nil {
			note("not cleaning up after the job: " + err.Error())
			return
		}
		if left = len(pids) + pending; left == 0 || benchBuild {
			for _, pid := range pids {
				kill(pid)
			}
			break
		}
		for _, pid := range pids {
			kill(pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if left > 0 && !benchBuild {
		note(fmt.Sprintf("%d processes that the job left are still there", left))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/ipcs")
	cmd.Env, cmd.WaitDelay = []string{"PATH=" + safePath}, time.Second
	out, err := cmd.Output()
	if left := guard.Segments(string(out), p.account); err == nil && len(left) > 0 {
		removeIPC(ctx, left)
	}
}
