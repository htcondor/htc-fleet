//go:build htc_seatbelt_bench

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// benchBuild is true only in a build for tests, which runs jobs as the
// person who runs the tests. Such a build signals nothing and removes
// nothing: it writes down what it would have done, in sweep.log beside the
// program's directory. It also lets the job's account own the program and
// the settings, as the person who runs the tests does.
const benchBuild = true

func record(line string) {
	program, err := self()
	if err != nil {
		return
	}
	name := filepath.Join(filepath.Dir(filepath.Dir(program)), "sweep.log")
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // beside the test's own build
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(f, line)
	_ = f.Close()
}

func kill(pid int) { record(fmt.Sprintf("kill %d", pid)) }

func removeIPC(_ context.Context, args []string) { record("ipcrm " + strings.Join(args, " ")) }

func note(msg string) { record("note " + msg) }
