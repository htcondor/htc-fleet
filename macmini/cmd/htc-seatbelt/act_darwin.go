//go:build !htc_seatbelt_bench

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// benchBuild is true only in a build for tests, which runs jobs as the
// person who runs the tests.
const benchBuild = false

// kill ends a process that the job left.
func kill(pid int) { _ = syscall.Kill(pid, syscall.SIGKILL) }

// removeIPC removes System V objects, as ipcrm's arguments say.
func removeIPC(ctx context.Context, args []string) {
	cmd := exec.CommandContext(ctx, "/usr/bin/ipcrm", args...) //nolint:gosec // ids that ipcs printed
	cmd.Env = []string{"PATH=" + safePath}
	_ = cmd.Run()
}

// note tells the job's error output what happened after the job.
func note(msg string) { fmt.Fprintln(os.Stderr, "htc-seatbelt:", msg) }
