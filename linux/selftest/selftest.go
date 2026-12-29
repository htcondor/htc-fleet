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
// fails. In WSL, a GPU that does not work in a job's container is dropped
// instead. In the job's container it runs again, with --in-job.
package selftest

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/linux/dockerwrap"
	"github.com/htcondor/htc-fleet/linux/evict"
	"github.com/htcondor/htc-fleet/linux/htcep"
)

const (
	cgroup = "/host/cgroup/htc-jobs.slice"
	uid    = 1900000001
)

var wrapper = htcep.Lib + "/docker"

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
func Main(args []string) int {
	if len(args) == 1 && args[0] == "--in-job" {
		return inJob()
	}
	if err := run(htcep.Settings(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "self-test: %v\n", err)
		return 1
	}
	return 0
}

// What run asks of the machine, apart for the tests.
var (
	trial     = runTrial
	convert   = runConvert
	gpuArgs   = func() []string { return htcep.GPUArgs(true) }
	wslGPU    = htcep.WSLGPU
	gpuBroken = htcep.GPUBroken
)

// run tests a job's container, and writes what works in it to out. In WSL a
// GPU that does not work in a job's container is dropped instead: the test
// runs again without it, the startd counts no GPU (HTC_EP_GPU_BROKEN), and
// gpuBroken says why, for owner-probe's GpuJobsReason. Jobs without the GPU
// still run.
func run(setting map[string]string, out io.Writer) error {
	gpu := slices.ContainsFunc(gpuArgs(), func(a string) bool { return strings.HasPrefix(a, "--gpus") }) // a job with the GPU would get it
	lent := gpu && wslGPU()                                                                              // by Windows, which may drop it
	if err := os.Remove(gpuBroken); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	broken := ""
	found, err := trial(setting, gpu)
	if err == nil && gpu && found["GPU"] != "yes" {
		err = errors.New("a job's container does not see the GPU")
		if lent {
			broken, err = err.Error(), nil
		}
	}
	if err != nil {
		if !lent {
			return err
		}
		broken = "a job's container with the GPU failed: " + err.Error()
		if _, err = trial(setting, false); err != nil {
			return err
		}
	}
	say("jobs' containers work")
	if _, err := fmt.Fprint(out, sifConfig(convert())); err != nil {
		return err
	}
	if broken == "" {
		return nil
	}
	say("the GPU is dropped, and only jobs without it run: " + broken)
	if err := os.WriteFile(gpuBroken+".new", []byte(broken+"\n"), 0o644); err != nil { //nolint:gosec // owner-probe reads it
		return err
	}
	if err := os.Rename(gpuBroken+".new", gpuBroken); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "HTC_EP_GPU_BROKEN = true")
	return err
}

// runTrial runs a job's container, as one with the GPU if gpu, and returns
// what works in it.
func runTrial(setting map[string]string, gpu bool) (map[string]string, error) {
	sandbox := htcep.Execute + "/dir_0"
	name := fmt.Sprintf("HTCJob0_0__PID%d", os.Getpid())
	removeTree(sandbox)
	if err := os.Mkdir(sandbox, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chown(sandbox, uid, uid); err != nil {
		return nil, err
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
		return nil, errors.New("this machine is not configured")
	}
	args := []string{"create", "--memory=512m", "--name", name, "--volume", sandbox + ":" + sandbox,
		"--workdir", sandbox, "--user", fmt.Sprintf("%d:%d", uid, uid), "--hostname", "self-test",
		"--network=" + network.Name, "-e", "HOME=" + sandbox}
	if gpu {
		args = append(args, "--device", "/dev/nvidiactl") // as the starter gives a job the GPU
	}
	create := exec.CommandContext(context.Background(), wrapper, append(args, image, htcep.Lib+"/self-test", "--in-job")...) //nolint:gosec // fixed arguments
	create.Stderr = os.Stderr
	if err := create.Run(); err != nil {
		return nil, fmt.Errorf("%s create: %w", wrapper, err)
	}
	started = exec.CommandContext(context.Background(), wrapper, "start", "-a", name) //nolint:gosec // a fixed command
	started.Stdin, started.Stdout, started.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := started.Start(); err != nil {
		started = nil
		return nil, fmt.Errorf("%s start: %w", wrapper, err)
	}
	go func() {
		_ = started.Wait()
		close(exited)
	}()
	if !waitFor(60*time.Second, func() bool { _, err := os.Stat(sandbox + "/result"); return err == nil || done() }) {
		return nil, errors.New("a job's container did nothing for a minute")
	}
	text, _ := htcep.Read(sandbox + "/result")
	found := map[string]string{}
	for _, word := range strings.Fields(text) {
		parts := strings.Split(word, "=")
		if len(parts) != 2 {
			return nil, fmt.Errorf("the result has %q", word)
		}
		found[parts[0]] = parts[1]
	}
	if len(found) == 0 {
		return nil, errors.New("a job's container did not run")
	}
	if err := kill(); err != nil {
		return nil, fmt.Errorf("jobs are not under %s, so they could not be killed in an emergency: %w", cgroup, err)
	}
	if !waitFor(10*time.Second, done) {
		return nil, errors.New("a job's container survived being killed")
	}
	return found, nil
}

// image is a small .sif image: a squashfs file system with Apptainer's
// action, a shell and /etc/passwd.
//
//go:embed image.sqfs
var image []byte

// runConvert converts image, in a job's directory, as a job's .sif image is
// converted, without loading it.
func runConvert() error {
	sandbox := htcep.Execute + "/dir_0"
	removeTree(sandbox)
	if err := os.Mkdir(sandbox, 0o700); err != nil {
		return err
	}
	defer removeTree(sandbox)
	if err := os.Chown(sandbox, uid, uid); err != nil {
		return err
	}
	return checkSIF(sandbox)
}

// checkSIF converts image in sandbox as a job's .sif image is converted,
// without loading it.
func checkSIF(sandbox string) error {
	const file = "self-test.sif"
	if err := os.WriteFile(sandbox+"/"+file, image, 0o600); err != nil {
		return err
	}
	if err := os.Chown(sandbox+"/"+file, uid, uid); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return dockerwrap.CheckConversion(ctx, sandbox, file, uid, uid)
}

// sifConfig is the configuration that says whether .sif images run here.
func sifConfig(err error) string {
	if err != nil {
		say(".sif images cannot be converted: " + err.Error())
		return "HasSIF = False\n"
	}
	say(".sif images run as Docker images")
	return "HasSIF = True\nSifMethod = \"oci\"\n"
}

// inJob writes what the job's container sees to a file in its directory,
// then waits to be killed.
func inJob() int {
	gpu, err := seesGPU()
	if err != nil {
		fmt.Fprintf(os.Stderr, "self-test: %v\n", err)
		return 1
	}
	has := "no"
	if gpu {
		has = "yes"
	}
	if err := os.WriteFile("result.new", []byte("GPU="+has+"\n"), 0o666); err != nil { //nolint:gosec // read by the self-test, as root
		fmt.Fprintf(os.Stderr, "self-test: %v\n", err)
		return 1
	}
	if err := os.Rename("result.new", "result"); err != nil {
		fmt.Fprintf(os.Stderr, "self-test: %v\n", err)
		return 1
	}
	time.Sleep(120 * time.Second)
	return 128 + int(syscall.SIGALRM)
}

// wslNvidiaSMI is where WSL has the nvidia-smi of Windows' driver.
var wslNvidiaSMI = "/usr/lib/wsl/lib/nvidia-smi"

// seesGPU is whether nvidia-smi lists a GPU. In WSL nvidia-smi may be only
// where Windows put it.
func seesGPU() (bool, error) {
	gpu, err := exec.CommandContext(context.Background(), "/bin/sh", "-c", `nvidia-smi -L || "$0" -L`, wslNvidiaSMI).Output()
	if _, failed := errors.AsType[*exec.ExitError](err); err != nil && !failed {
		return false, err
	}
	return strings.Contains(string(gpu), "GPU"), nil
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
