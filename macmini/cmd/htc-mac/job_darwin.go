package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/htcondor/htc-fleet/macmini/sandbox"
)

// startJob is HTCondor's USER_JOB_WRAPPER. The starter runs it as the slot's
// account with the job's command as its arguments. It confines itself and then
// becomes the job, or exits without having run it.
func startJob(c *config, command []string) error {
	if len(command) == 0 {
		return errors.New("no command")
	}
	if os.Geteuid() == 0 || os.Getuid() == 0 {
		return errors.New("a job must not run as root")
	}
	if c.JobUser != "" {
		u, err := user.Lookup(c.JobUser)
		if err != nil {
			return err
		}
		if u.Uid != strconv.Itoa(os.Getuid()) {
			return fmt.Errorf("running as uid %d, not as %s", os.Getuid(), c.JobUser)
		}
	}
	dir, err := sandbox.JobDir(c.Execute, os.Getenv("_CONDOR_SCRATCH_DIR"), os.Getuid())
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	set := sandbox.HomeEnv(dir, tmp, "job", c.Proxy)
	if c.Port != 0 {
		set["HTC_PORT"] = strconv.Itoa(c.Port)
	}
	env := sandbox.JobEnv(os.Environ(), set)

	if c.GuardSocket != "" {
		if err := ask(c.GuardSocket, "start"); err != nil {
			return fmt.Errorf("the guard did not let the job start: %w", err)
		}
	}
	// Nothing that the starter has open may reach the job, except its input and output.
	for fd := 3; fd < 4096; fd++ {
		syscall.CloseOnExec(fd)
	}
	// A limit that the job cannot raise on how many processes it has. It counts
	// all processes of the account, so it makes sense only for an account of its own.
	if c.JobUser != "" && c.MaxProcesses > 0 {
		n := uint64(c.MaxProcesses)
		if err := syscall.Setrlimit(7, &syscall.Rlimit{Cur: n, Max: n}); err != nil { // RLIMIT_NPROC
			return err
		}
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return err
	}
	box := c.sandbox(dir)
	if err := box.Enter(); err != nil {
		return err
	}
	// The kernel holds the job's first process to its memory. The guard looks
	// after the children, which do not inherit this.
	if c.MemoryMB > 0 {
		command = append([]string{"/usr/sbin/taskpolicy", "-m", strconv.Itoa(c.MemoryMB)}, command...)
	}
	return fmt.Errorf("%s: %w", command[0], syscall.Exec(command[0], command, env))
}

// sandbox is what the settings let a job in dir do.
func (c *config) sandbox(dir string) sandbox.Options {
	o := sandbox.Options{Dir: dir, GPU: c.GPU, Port: c.Port, Proxy: c.Proxy, Semaphores: c.Semaphores}
	if c.Software != "" {
		o.Software = []string{c.Software}
	}
	return o
}
