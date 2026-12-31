package main

import (
	"fmt"
	"os"
	"syscall"
)

// rlimitNPROC is RLIMIT_NPROC of sys/resource.h, which package syscall lacks.
const rlimitNPROC = 7

// runChild enters the sandbox and becomes the job. It decides everything
// again from the settings and its environment, as the wrapper did, and
// takes nothing from its parent but the job's command. It returns only if
// the job did not start, having said why to its parent.
func runChild(command []string) {
	out := os.Stderr
	if isPipe(childReport) {
		out = os.NewFile(childReport, "report")
	}
	fail := func(err error) {
		_, _ = fmt.Fprintln(out, err)
		os.Exit(1)
	}
	// The report too closes when the job starts, which tells the parent that it did.
	closeOnExec()
	env := os.Environ()
	os.Clearenv()
	_ = os.Setenv("PATH", safePath)
	program, err := self()
	if err != nil {
		fail(err)
	}
	s, err := loadSettings(program)
	if err != nil {
		fail(err)
	}
	a, err := whoAmI(s)
	if err != nil {
		fail(err)
	}
	p, err := prepare(s, a, env, command)
	if err != nil {
		fail(err)
	}
	if err := makeTmp(p.dir); err != nil {
		fail(err)
	}
	if err := setLimits(p); err != nil {
		fail(err)
	}
	if err := p.box.Enter(); err != nil {
		fail(err)
	}
	fail(fmt.Errorf("%s: %w", p.command[0], syscall.Exec(p.command[0], p.command, p.env))) //nolint:gosec // the job, in its sandbox
}

// setLimits sets the limits that the job cannot raise.
func setLimits(p *plan) error {
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return fmt.Errorf("core size limit: %w", err)
	}
	// It counts all processes of the account, which is the job's alone.
	if err := lower(rlimitNPROC, p.maxProcesses); err != nil {
		return fmt.Errorf("process limit: %w", err)
	}
	if err := lower(syscall.RLIMIT_NOFILE, p.maxOpenFiles); err != nil {
		return fmt.Errorf("open file limit: %w", err)
	}
	return nil
}

// lower sets both limits of resource to n, or to the hard limit if that is
// lower. With 0 it leaves them alone.
func lower(resource, n int) error {
	if n <= 0 {
		return nil
	}
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(resource, &rl); err != nil {
		return err
	}
	v := min(uint64(n), rl.Max) //nolint:gosec // n > 0
	return syscall.Setrlimit(resource, &syscall.Rlimit{Cur: v, Max: v})
}
