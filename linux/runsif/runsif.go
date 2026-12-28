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

// Package runsif runs a job in its .sif image, with Apptainer, inside the
// job's own Docker container.
//
// The arguments are the job's. Its command and image are in its ad.
// Everything here is the job's to change; what confines it is the container
// around this one.
package runsif

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const testImage = "/usr/libexec/condor/exit_37.sif"

// cache has the Pelican cache's socket, if this machine has the cache.
var cache = "/run/htc-ep-cache"

// An exit is an end with a message for the job.
type exit string

func (e exit) Error() string { return string(e) }

var escaped = regexp.MustCompile(`\\(.)`)

// jobAd reads a job's ad: names in lower case, strings without their quotes.
func jobAd(path string) (map[string]string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the job's ad, which HTCondor names
	if err != nil {
		return nil, err
	}
	ad := map[string]string{}
	for line := range strings.Lines(string(b)) {
		name, value, ok := strings.Cut(strings.TrimRight(line, "\r\n"), " = ")
		if !ok {
			continue
		}
		if v, ok := strings.CutPrefix(value, `"`); ok {
			value = escaped.ReplaceAllString(strings.TrimSuffix(v, `"`), "$1")
		}
		ad[strings.ToLower(name)] = value
	}
	return ad, nil
}

// apptainer is the apptainer command up to the image, with HTCondor's own
// options.
func apptainer(scratch, target string) []string {
	command := []string{"apptainer", "-s", "exec", "--contain", "--ipc", "-W", scratch}
	if exists("/dev/nvidiactl") {
		command = append(command, "--nv")
	} else if exists("/dev/dxg") {
		// The GPU that Windows lends to WSL, and its libraries from Windows,
		// after the image's own. Not yet tried on WSL.
		command = append(command, "--nv", "-B", "/dev/dxg", "-B", "/usr/lib/wsl", "--env", "APPEND_LD_LIBRARY_PATH=/usr/lib/wsl/lib")
	}
	if fi, err := os.Stat(cache); err == nil && fi.IsDir() && os.Getenv("HTC_EP_PELICAN_CACHE") != "" { // the docker wrapper's
		command = append(command, "-B", cache)
	}
	if target != "" {
		return append(command, "-B", scratch+":"+target, "--pwd", target, "-H", scratch+":"+target)
	}
	return append(command, "-B", scratch, "--pwd", scratch, "-H", scratch)
}

// exists is whether a path exists.
var exists = func(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// works is whether a command in an image ends as it should.
func works(image, scratch string, command []string, code int) (bool, error) {
	cmd := exec.CommandContext(context.Background(), "apptainer", append(append(apptainer(scratch, "")[1:], image), command...)...) //nolint:gosec // the job's own
	err := cmd.Run()
	if _, failed := errors.AsType[*exec.ExitError](err); err != nil && !failed {
		return false, err
	}
	return cmd.ProcessState.ExitCode() == code, nil
}

var squashfs = regexp.MustCompile(`\|([0-9]+)-[0-9]+\s*\|FS \(Squashfs`)

// unpack unpacks the image's file system, for a kernel that cannot run
// programs from a FUSE mount.
func unpack(image, folder string) error {
	removeTree(folder)
	listing, err := exec.CommandContext(context.Background(), "apptainer", "sif", "list", image).Output() //nolint:gosec // the job's own image
	if err != nil {
		return err
	}
	m := squashfs.FindSubmatch(listing)
	if m == nil {
		return exit("htc-ep: there is no file system in " + basename(image))
	}
	cmd := exec.CommandContext(context.Background(), "/usr/libexec/apptainer/bin/unsquashfs", "-q", "-n", "-no-xattrs", "-d", folder, //nolint:gosec // the job's own image
		"-o", string(m[1]), image)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if _, failed := errors.AsType[*exec.ExitError](err); !failed {
			return err
		}
		return exit("htc-ep: could not unpack " + basename(image))
	}
	return nil
}

// removeTree removes a directory and what is in it. A link or a file stays.
func removeTree(path string) {
	if fi, err := os.Lstat(path); err == nil && fi.IsDir() {
		_ = os.RemoveAll(path)
	}
}

// basename is what follows the last slash.
func basename(path string) string { return path[strings.LastIndexByte(path, '/')+1:] }

// selfTest writes what works here to a file, then waits to be killed.
func selfTest(scratch string) error {
	ok, err := works(testImage, scratch, []string{"/exit_37"}, 37)
	if err != nil {
		return err
	}
	sif := "fuse"
	if !ok {
		sif = "no"
		if unpack(testImage, scratch+"/image") == nil {
			if ok, err := works(scratch+"/image", scratch, []string{"/exit_37"}, 37); err == nil && ok {
				sif = "unpacked"
			}
		}
	}
	gpu, err := exec.CommandContext(context.Background(), "/bin/sh", "-c",
		// In WSL nvidia-smi may be only where Windows put it.
		"nvidia-smi -L || /usr/lib/wsl/lib/nvidia-smi -L").Output()
	if _, failed := errors.AsType[*exec.ExitError](err); err != nil && !failed {
		return err
	}
	has := "no"
	if strings.Contains(string(gpu), "GPU") {
		has = "yes"
	}
	if err := os.WriteFile(scratch+"/result.new", []byte("SIF="+sif+"\nGPU="+has+"\n"), 0o666); err != nil { //nolint:gosec // read by the self-test, as root
		return err
	}
	if err := os.Rename(scratch+"/result.new", scratch+"/result"); err != nil {
		return err
	}
	// Killed by its alarm, this would end as a shell reports it.
	time.Sleep(120 * time.Second)
	return exit("")
}

var targetDir = regexp.MustCompile(`^/[^:,]+$`)

// Main runs the job, or with --self-test tests what works.
func Main(args []string) int {
	err := run(args)
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[exit](err); ok {
		if e == "" {
			return 128 + int(syscall.SIGALRM)
		}
		fmt.Fprintln(os.Stderr, e)
		return 1
	}
	fmt.Fprintf(os.Stderr, "run-sif: %v\n", err)
	return 1
}

func run(args []string) error {
	scratch, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := errors.Join(os.Setenv("APPTAINER_TMPDIR", scratch), os.Setenv("APPTAINER_CACHEDIR", scratch+"/.apptainer")); err != nil {
		return err
	}
	if len(args) == 1 && args[0] == "--self-test" {
		return selfTest(scratch)
	}
	path, ok := os.LookupEnv("_CONDOR_JOB_AD")
	if !ok {
		return errors.New("_CONDOR_JOB_AD is not set")
	}
	ad, err := jobAd(path)
	if err != nil {
		return err
	}
	command, ok := ad["cmd"]
	if !ok {
		return errors.New("the job's ad has no Cmd")
	}
	transfer, ok := ad["transferexecutable"]
	if !ok || strings.EqualFold(transfer, "true") {
		command = "./" + basename(command)
	}
	container, ok := ad["containerimage"]
	if !ok {
		return errors.New("the job's ad has no ContainerImage")
	}
	image := join(scratch, imageFile(container))
	if fi, err := os.Stat(image); err == nil && fi.Mode().IsRegular() {
		ok, err := works(image, scratch, []string{"/bin/sh", "-c", "exit 37"}, 37)
		if err != nil {
			return err
		}
		if !ok {
			if err := unpack(image, scratch+"/.image"); err != nil {
				return err
			}
			image = scratch + "/.image"
		}
	}
	target := ad["containertargetdir"]
	if !targetDir.MatchString(target) {
		target = ""
	}
	program, err := exec.LookPath("apptainer")
	if err != nil {
		return err
	}
	argv := append(append(apptainer(scratch, target), image, command), args...)
	return syscall.Exec(program, argv, os.Environ()) //nolint:gosec // the job's own command
}

// imageFile is the name of the file that HTCondor transferred an image to:
// the last part of the path of its URL, or of the path that it is.
func imageFile(image string) string {
	if u, err := url.Parse(image); err == nil && u.Opaque != "" {
		return basename(u.Opaque)
	}
	image, _, _ = strings.Cut(image, "#")
	image, _, _ = strings.Cut(image, "?")
	return basename(image)
}

// join is a file's name in a folder.
func join(folder, name string) string {
	if folder == "" || strings.HasSuffix(folder, "/") {
		return folder + name
	}
	return folder + "/" + name
}
