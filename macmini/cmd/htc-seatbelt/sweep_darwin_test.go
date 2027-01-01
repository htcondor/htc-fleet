package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestSweepRefusal(t *testing.T) {
	free := facts{Dedicated: true, LoggedIn: []int{501, 502}, Owners: []uint32{0}}
	if why := sweepRefusal(601, free); why != "" {
		t.Error("a slot's account:", why)
	}
	for what, c := range map[string]struct {
		uid int
		f   facts
	}{
		"root":                {0, free},
		"a negative uid":      {-2, free},
		"logged in":           {502, free},
		"the console's owner": {501, free},
		"owns htc-seatbelt":   {601, facts{Dedicated: true, Owners: []uint32{0, 601}}},
		"an administrator":    {601, facts{Dedicated: true, Admin: true}},
		"not dedicated":       {601, facts{}},
	} {
		if why := sweepRefusal(c.uid, c.f); why == "" {
			t.Errorf("%s: not refused", what)
		}
	}
	// This test's own account is always refused: the person who runs it is
	// logged in, or owns the program.
	me := os.Getuid()
	if why := sweepRefusal(me, facts{Dedicated: true, LoggedIn: loggedIn(), Owners: []uint32{uint32(me)}}); why == "" { //nolint:gosec // a uid
		t.Error("the sweep would end this account's processes")
	}
}

func TestLoggedInFindsThisSession(t *testing.T) {
	if os.Getenv("CI") != "" {
		t.Skip("a runner has nobody logged in")
	}
	if !slices.Contains(loggedIn(), os.Getuid()) {
		t.Errorf("uid %d is not among %v", os.Getuid(), loggedIn())
	}
}

func TestVictims(t *testing.T) {
	const uid, me, starter = 601, 1000, 900
	procs := []proc{
		{PID: 1, Parent: 0, RUID: 0, ParentRUID: 0},           // launchd
		{PID: me, Parent: starter, RUID: uid, ParentRUID: 0},  // the wrapper
		{PID: 1001, Parent: 1, RUID: uid, ParentRUID: 0},      // a daemon that the job left
		{PID: 1002, Parent: 1001, RUID: uid, ParentRUID: uid}, // its child
		{PID: 1003, Parent: me, RUID: uid, ParentRUID: uid},   // the wrapper's
		{PID: 1004, Parent: 1, RUID: 502, ParentRUID: 0},      // somebody else's
		{PID: 1005, Parent: 1, RUID: uid, ParentRUID: 0, Zombie: true},
		{PID: 1006, Parent: 1007, RUID: uid, ParentRUID: -1}, // its parent just went
		{PID: 1008, Parent: 1, RUID: 0, ParentRUID: 0},       // root's
	}
	pids, pending, err := victims(procs, uid, me)
	if err != nil || !slices.Equal(pids, []int{1001, 1002, 1003}) || pending != 1 {
		t.Errorf("%v %d %v", pids, pending, err)
	}
	// Another starter runs a process as the account: all are left alone.
	other := append(slices.Clone(procs), proc{PID: 1010, Parent: 950, RUID: uid, ParentRUID: 0})
	if pids, _, err := victims(other, uid, me); err == nil || !strings.Contains(err.Error(), "runs more than this job") || pids != nil {
		t.Errorf("with another starter's: %v %v", pids, err)
	}
	// A process that the job ran from a setuid program is still the account's.
	setuid := []proc{{PID: 1011, Parent: 1, RUID: uid, ParentRUID: 0}}
	if pids, _, err := victims(setuid, uid, me); err != nil || !slices.Equal(pids, []int{1011}) {
		t.Errorf("%v %v", pids, err)
	}
	if pids, pending, err := victims(nil, uid, me); err != nil || pids != nil || pending != 0 {
		t.Errorf("none: %v %d %v", pids, pending, err)
	}
}

// accountProcs finds this test, by its real uid, and its parent.
func TestAccountProcs(t *testing.T) {
	procs, err := accountProcs(os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		if p.PID == os.Getpid() {
			if p.Parent != os.Getppid() || p.RUID != os.Getuid() || p.ParentRUID < 0 {
				t.Errorf("%+v", p)
			}
			return
		}
	}
	t.Errorf("this process is not among %d", len(procs))
}
