package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/htcondor/htc-fleet/macmini/sandbox"
)

// safePath is the PATH of htc-seatbelt itself, and of a job that has none.
const safePath = sandbox.SystemPath

// plan is how a job is to run.
type plan struct {
	command []string // what to run, with its arguments
	env     []string
	dir     string // the job's directory
	box     sandbox.Options

	uid          int
	account      string
	dedicated    bool     // the account matched DEDICATED_EXECUTE_ACCOUNT_REGEXP
	owners       []uint32 // of the program and the settings
	maxProcesses int
	maxOpenFiles int
}

// account is what is known of the account that the job runs as.
type account struct {
	uid       int
	name      string
	condorUID int // HTCondor's own account; -1 if there is none
	nobodyUID int // -1 if there is none
}

// whoAmI describes the account of this process.
func whoAmI(s *settings) (account, error) {
	a := account{uid: os.Getuid(), condorUID: s.CondorUID, nobodyUID: -1}
	if os.Geteuid() != a.uid {
		return a, errors.New("the real and effective uid differ")
	}
	u, err := user.LookupId(strconv.Itoa(a.uid))
	if err != nil {
		return a, fmt.Errorf("uid %d has no name: %w", a.uid, err)
	}
	a.name = u.Username
	if a.condorUID < 0 {
		if c, err := user.Lookup("condor"); err == nil {
			a.condorUID, _ = strconv.Atoi(c.Uid)
		}
	}
	if n, err := user.Lookup("nobody"); err == nil {
		a.nobodyUID, _ = strconv.Atoi(n.Uid)
	}
	return a, nil
}

// refuse says why a job must not run as a, or nil.
func refuse(s *settings, a account, owners []uint32) error {
	switch {
	case a.uid == 0:
		return errors.New("a job must not run as root")
	case a.uid == a.condorUID || a.name == "condor":
		return fmt.Errorf("a job must not run as HTCondor's own account, %s", a.name)
	case a.uid == a.nobodyUID || a.name == "nobody":
		return errors.New("a job must not run as nobody; set SLOT<N>_USER to an account of each slot's own")
	case s.Dedicated == nil || !s.Dedicated.MatchString(a.name):
		return fmt.Errorf("the job's account, %s, does not match DEDICATED_EXECUTE_ACCOUNT_REGEXP", a.name)
	case !benchBuild && slices.Contains(owners, uint32(a.uid)): //nolint:gosec // a uid is not negative
		return fmt.Errorf("the job's account, %s, owns htc-seatbelt or its settings", a.name)
	}
	return sandbox.Available()
}

// prepare decides how command is to run, from the settings and the
// environment that the starter gave, or says why it must not.
func prepare(s *settings, a account, env []string, command []string) (*plan, error) {
	if len(command) == 0 {
		return nil, errors.New("no command; the admin commands are those of htc-seatbelt-admin")
	}
	if err := refuse(s, a, s.Owners); err != nil {
		return nil, err
	}
	// dyld removes them from a program with the hardened runtime.
	for _, kv := range env {
		if strings.HasPrefix(kv, "DYLD_") {
			return nil, errors.New("a job's DYLD_ variables reach htc-seatbelt: sign it with the hardened runtime (codesign -o runtime)")
		}
	}
	dir, err := sandbox.JobDir(s.Execute, lookup(env, "_CONDOR_SCRATCH_DIR"), a.uid)
	if err != nil {
		return nil, err
	}
	box := boxOf(s, dir)
	if _, _, err := box.Profile(); err != nil {
		return nil, err
	}
	p := &plan{command: command, dir: dir, box: box, uid: a.uid, account: a.name, owners: s.Owners,
		maxProcesses: s.MaxProcesses, maxOpenFiles: s.MaxOpenFiles, dedicated: s.Dedicated.MatchString(a.name)}
	p.env = sandbox.JobEnv(env, sandbox.HomeEnv(dir, filepath.Join(dir, ".tmp"), a.name, box.Proxy))
	// The kernel holds the job's first process to its memory. Its children
	// do not inherit this.
	if s.MemoryMB > 0 {
		p.command = append([]string{"/usr/sbin/taskpolicy", "-m", strconv.Itoa(s.MemoryMB)}, command...)
	}
	return p, nil
}

// lookup returns the value of name in env, or "".
func lookup(env []string, name string) string {
	for _, kv := range slices.Backward(env) {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v
		}
	}
	return ""
}
