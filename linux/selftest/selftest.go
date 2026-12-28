// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package selftest runs before the machine joins the pool: it creates a job's
// container as the starter would, sees what works in it, and kills it the
// way evict does. It writes HTCondor configuration to standard output, or
// fails.
package selftest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/linux/evict"
	"github.com/htcondor/htc-fleet/linux/htcep"
)

const (
	cgroup = "/host/cgroup/htc-jobs.slice"
	uid    = 1900000001
)

var wrapper = htcep.Lib + "/docker"

// An exit ends the test with a message.
type exit string

func (e exit) Error() string { return string(e) }

func waitFor(d time.Duration, check func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if check() {
			return true
		}
	}
	return false
}

func say(text string) { fmt.Fprintln(os.Stderr, "self-test:", text) }

// Main runs the test.
func Main([]string) int {
	err := run()
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[exit](err); ok {
		fmt.Fprintln(os.Stderr, string(e))
	} else {
		fmt.Fprintf(os.Stderr, "self-test: %v\n", err)
	}
	return 1
}

// methods say what each way to run .sif images means.
var methods = map[string]string{"fuse": ".sif images are mounted with FUSE", "unpacked": ".sif images are unpacked for each job",
	"no": ".sif images do not work here"}

func run() error {
	setting := htcep.Settings()
	sandbox := htcep.Execute + "/dir_0"
	name := fmt.Sprintf("HTCJob0_0__PID%d", os.Getpid())
	removeTree(sandbox)
	if err := os.Mkdir(sandbox, 0o700); err != nil {
		return err
	}
	if err := os.Chown(sandbox, uid, uid); err != nil {
		return err
	}
	var started *exec.Cmd
	exited := make(chan struct{})
	done := func() bool {
		select {
		case <-exited:
			return true
		default:
			return false
		}
	}
	defer func() {
		if started != nil && !done() {
			_ = started.Process.Signal(syscall.SIGKILL)
		}
		_ = exec.CommandContext(context.Background(), wrapper, "rm", "-f", name).Run() //nolint:gosec // a fixed command
		removeTree(sandbox)
	}()

	network, ok := htcep.Networks[setting["JOB_NETWORK"]]
	image, set := setting["IMAGE"]
	if !ok || !set {
		return errors.New("this machine is not configured")
	}
	create := exec.CommandContext(context.Background(), wrapper, "create", "--memory=512m", "--name", name, "--volume", sandbox+":"+sandbox, //nolint:gosec // fixed arguments
		"--workdir", sandbox, "--user", fmt.Sprintf("%d:%d", uid, uid), "--hostname", "self-test",
		"--network="+network.Name, "-e", "HOME="+sandbox, image, htcep.Lib+"/run-sif", "--self-test")
	create.Stderr = os.Stderr
	if err := create.Run(); err != nil {
		return fmt.Errorf("%s create: %w", wrapper, err)
	}
	started = exec.CommandContext(context.Background(), wrapper, "start", "-a", name) //nolint:gosec // a fixed command
	started.Stdin, started.Stdout, started.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := started.Start(); err != nil {
		started = nil
		return fmt.Errorf("%s start: %w", wrapper, err)
	}
	go func() {
		_ = started.Wait()
		close(exited)
	}()
	if !waitFor(60*time.Second, func() bool { _, err := os.Stat(sandbox + "/result"); return err == nil || done() }) {
		return exit("self-test: a job's container did nothing for a minute")
	}
	text, _ := htcep.Read(sandbox + "/result")
	found := map[string]string{}
	for _, word := range strings.Fields(text) {
		parts := strings.Split(word, "=")
		if len(parts) != 2 {
			return fmt.Errorf("the result has %q", word)
		}
		found[parts[0]] = parts[1]
	}
	if len(found) == 0 {
		return exit("self-test: a job's container did not run")
	}
	if err := kill(); err != nil {
		return exit(fmt.Sprintf("self-test: jobs are not under %s, so they could not be killed in an emergency: %v", cgroup, err))
	}
	if !waitFor(10*time.Second, done) {
		return exit("self-test: a job's container survived being killed")
	}
	method, ok := methods[found["SIF"]]
	if !ok {
		return fmt.Errorf("the result has SIF %q", found["SIF"])
	}
	say(method)
	for _, a := range htcep.GPUArgs() {
		if strings.HasPrefix(a, "--gpus") {
			gpu, ok := found["GPU"]
			if !ok {
				return errors.New("the result has no GPU")
			}
			if gpu != "yes" {
				return exit("self-test: a job's container does not see the GPU")
			}
			break
		}
	}
	hasSIF := "True"
	if found["SIF"] == "no" {
		hasSIF = "False"
	}
	_, err := fmt.Printf("HasSIF = %s\nSifMethod = \"%s\"\n", hasSIF, found["SIF"])
	return err
}

// kill kills every job's container, as evict does.
func kill() error {
	if killed, err := evict.KillContainers(); !killed {
		return errors.Join(errors.New("no job's container was found"), err)
	}
	return nil
}

// removeTree removes a directory and what is in it. A link or a file stays.
func removeTree(path string) {
	if fi, err := os.Lstat(path); err == nil && fi.IsDir() {
		_ = os.RemoveAll(path)
	}
}
