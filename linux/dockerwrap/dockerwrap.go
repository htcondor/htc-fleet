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

// Package dockerwrap is Docker, as HTCondor on this machine may use it.
//
// HTCondor runs it in place of the docker command. A job's container is
// created from a fixed set of options; only its name, size, environment,
// sandbox, image and command come from the starter, and an option not
// expected here is refused. Images are downloaded from inside this
// container, behind the guard's rules, because the Docker daemon could be
// redirected to the owner's network. A .sif image is converted to a Docker
// image when its container is created; see sif.go.
package dockerwrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/sifimage"
)

const (
	ours      = "chtc-job/"     // jobs' images on this machine
	annotated = "htcondor.org/" // HTCondor's second tag on each, which names the user
	firstUID  = "1900000000"
	label     = "edu.wisc.chtc.htc-ep.job=true" // job_label in release.json
)

// docker is the Docker command that this one stands in for.
var docker = "/usr/bin/docker"

var (
	container = regexp.MustCompile(`^HTCJob[0-9]+_[0-9]+_[A-Za-z0-9_]*_PID[0-9]+$`)
	sandboxes = regexp.MustCompile(`^` + regexp.QuoteMeta(htcep.Execute) + `/dir_[0-9]+(/scratch)?$`)
)

// options are what the starter passes to "docker create", and whether each
// has a value.
var options = map[string]bool{
	"--cpuset-cpus": true, "--cpu-shares": true, "--memory": true, "--cap-drop": true, "--cap-add": true,
	"--security-opt": true, "--init": false, "--name": true, "--label": true, "--log-driver": true,
	"-e": true, "--volume": true, "--device": true, "--workdir": true, "--user": true, "--group-add": true,
	"--network": true, "--hostname": true, "--shm-size": true, "--entrypoint": true,
}

// A refusal is why a command may not run. It is logged.
type refusal string

func (r refusal) Error() string { return string(r) }

func refusef(format string, a ...any) error { return refusal(fmt.Sprintf(format, a...)) }

// A failure is a command that could not be carried out. It is not logged.
type failure string

func (f failure) Error() string { return string(f) }

// wrapper is what decides a command: the settings, and how it sees this
// container.
type wrapper struct {
	setting map[string]string
	read    func(path string) (string, bool)
	// jobAd is the ad that the starter wrote in a job's directory; nil is
	// readJobAd.
	jobAd       func(ctx context.Context, j job) (string, bool)
	exists      func(path string) bool
	gpuShared   func() bool // whether HTC_EP_SHARE_GPU shares the GPU that Windows lends
	cacheSocket string
	// fault is why no job may start at the moment, or "", for a setting of
	// HTC_EP_JOB_NETWORK.
	fault func(ctx context.Context, network string) string
	sleep func(ctx context.Context, d time.Duration) bool
	// converter makes the image of a .sif job; nil is convert.
	converter func(ctx context.Context, j job) error
	// mark records that the job of a GlobalJobId waits to be evicted, as
	// markLeaving does; nil is markLeaving.
	mark func(id string, need int64) func(keep bool)
	// leaveWait, faultCheck and roomCheck are, if not 0, the waits of
	// those names.
	leaveWait, faultCheck, roomCheck time.Duration
}

// or is a wait, or its default if it is 0.
func or(d, otherwise time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return otherwise
}

// Main runs a docker command for HTCondor, or refuses it.
func Main(args []string) int {
	w := wrapper{
		setting:     htcep.Settings(),
		read:        htcep.Read,
		exists:      exists,
		gpuShared:   htcep.GPUShared,
		cacheSocket: htcep.CacheSocket,
		fault:       machineFault,
		sleep:       sleep,
	}
	return w.main(args)
}

func (w wrapper) main(args []string) int {
	if _, ok := htcep.Networks[w.setting["JOB_NETWORK"]]; !ok || w.setting["IMAGE"] == "" {
		return report(refusal("no settings"))
	}
	command, rest := "", []string(nil)
	if len(args) > 0 {
		command, rest = args[0], args[1:]
	}
	var err error
	switch command {
	case "create":
		return w.create(rest)
	case "pull":
		ctx, stop := dieWithParent()
		defer stop()
		if len(rest) == 0 {
			return report(failure("docker pull names no image"))
		}
		return w.pull(ctx, rest[len(rest)-1])
	case "images":
		if slices.Equal(rest, []string{"--format", listFormat}) {
			return w.list(context.Background())
		}
	case "rmi":
		if len(rest) == 1 && rest[0] != w.setting["IMAGE"] {
			return w.remove(context.Background(), rest[0])
		}
	}
	if args, err = w.translate(args); err != nil {
		return report(err)
	}
	return run(args)
}

// run runs Docker in place of this program.
func run(args []string) int {
	argv := append([]string{docker}, args...)
	if err := syscall.Exec(docker, argv, os.Environ()); err != nil { //nolint:gosec // the options are checked
		fmt.Fprintf(os.Stderr, "htc-ep: %s: %v\n", docker, err)
	}
	return 1
}

// create creates a job's container once the machine is ready for it.
func (w wrapper) create(args []string) int {
	ctx, stop := dieWithParent()
	defer stop()
	out, j, err := w.createCommand(ctx, args)
	if err != nil {
		return report(err)
	}
	var converting error
	if sifimage.IsConverted(j.image) {
		convert := w.converter
		if convert == nil {
			convert = w.convert
		}
		for try := 1; ; try++ {
			converting = convert(ctx, j)
			if ctx.Err() != nil {
				return 1
			}
			if _, ok := errors.AsType[refusal](converting); ok {
				return report(converting)
			}
			full, ok := errors.AsType[tooFull](converting)
			if !ok {
				break
			}
			if total := totalSpace(j.workdir); total > 0 && full.need > total {
				return report(refusef("the .sif image needs %d MiB free to be converted, with the image, and the disk here holds "+
					"%d MiB in all", inMiB(full.need), total>>20))
			}
			if !w.leave(ctx, j, full, try < mostTries) {
				if ctx.Err() != nil {
					return 1
				}
				return report(full)
			}
		}
	}
	// A conversion that failed, not for its image, waits for a fault as
	// well.
	fault := w.waitOutFault(ctx, j)
	if ctx.Err() != nil {
		return 1
	}
	if fault != "" {
		return report(refusal(fault))
	}
	if converting != nil {
		return report(converting)
	}
	if code := w.redownload(ctx, args); code != 0 {
		return code
	}
	return run(out[1:])
}

// mostTries is how many times a job converts its image while room comes
// and goes.
const mostTries = 3

// leave records that the disk is too full for a job's conversion, and waits
// for the startd to evict the job, as owner-probe then tells it to; the job
// then runs elsewhere. It reports whether the disk had room for the
// conversion first, if told to look: the conversion is then tried again.
func (w wrapper) leave(ctx context.Context, j job, full tooFull, look bool) bool {
	done := w.leaveFor(ctx, j, max(full.need, 1))
	step := or(w.roomCheck, roomCheck)
	for waited := time.Duration(0); waited < or(w.leaveWait, leaveWait); waited += step {
		if !w.sleep(ctx, step) {
			break
		}
		if free := freeSpace(j.workdir); look && full.need > 0 && free >= full.need {
			done(false)
			return true
		}
	}
	done(true)
	return false
}

// waitOutFault waits, while the machine has a fault, for the startd to
// evict the job over it, as it does every job, and is the fault that is
// left, or "". Failing at once would put the job on hold.
func (w wrapper) waitOutFault(ctx context.Context, j job) string {
	network := w.setting["JOB_NETWORK"]
	fault := w.fault(ctx, network)
	if fault == "" {
		return ""
	}
	done := w.leaveFor(ctx, j, 0)
	defer done(false)
	step := or(w.faultCheck, faultCheck)
	for waited := time.Duration(0); fault != "" && waited < or(w.leaveWait, leaveWait); waited += step {
		if !w.sleep(ctx, step) {
			break
		}
		fault = w.fault(ctx, network)
	}
	return fault
}

// redownload downloads a job's image again, as pull does, if it is gone:
// HTCondor may have let it go for another job after this one's starter
// downloaded it. Docker itself never downloads one.
func (w wrapper) redownload(ctx context.Context, args []string) int {
	_, image, _, err := parseCreate(args)
	if err != nil {
		return report(err)
	}
	if image == w.setting["IMAGE"] {
		return 0
	}
	name, err := w.jobsImage(image)
	if err != nil {
		return report(err)
	}
	found, err := present(ctx, name)
	if ctx.Err() != nil {
		return 1
	}
	if err != nil {
		return report(failure(err.Error()))
	}
	if found {
		return 0
	}
	return w.pull(ctx, image)
}

// translate is a command that main does not carry out itself as Docker
// gets it: with the names that images have on this machine, or as it is if
// it changes nothing.
func (w wrapper) translate(args []string) ([]string, error) {
	command, rest := "", []string(nil)
	if len(args) > 0 {
		command, rest = args[0], args[1:]
	}
	switch {
	case command == "tag" && len(rest) == 2:
		// The starter gives an image the user's name for it, and nothing
		// else: what has a job's image's own name is what was downloaded
		// under it.
		if user, image, ok := strings.Cut(strings.TrimPrefix(rest[1], annotated), "/"); !strings.HasPrefix(rest[1], annotated) ||
			!ok || user == "" || image != rest[0] {
			return nil, refusef("docker tag %s %s is not allowed", rest[0], rest[1])
		}
		from, err := w.local(rest[0])
		if err != nil {
			return nil, err
		}
		to, err := w.local(rest[1])
		return []string{"tag", from, to}, err
	case command == "images" && len(rest) == 2 && rest[0] == "-q":
		name, err := w.local(rest[1])
		return []string{"images", "-q", name}, err
	case command == "inspect" && len(rest) == 3 && rest[0] == "--format" && rest[1] == "{{.Architecture}}":
		name, err := w.local(rest[2])
		return []string{args[0], args[1], args[2], name}, err
	case len(args) >= 3 && args[0] == "container" && args[1] == "prune" && args[2] == "-f":
		ctx := context.Background()
		logResults(ctx, leftBehind(ctx))
		w.removeUnnamed(ctx)
		return append(slices.Clone(args), "--filter=label="+label), nil // the owner may use HTCondor too
	case command == "rm":
		var named []string
		for _, a := range rest {
			if container.MatchString(a) {
				named = append(named, a)
			}
		}
		logResults(context.Background(), named)
		return args, nil
	case slices.Contains([]string{"start", "kill", "pause", "unpause", "inspect", "images", "info", "-v"}, command):
		return args, nil
	}
	return nil, refusef("docker %s is not allowed", command)
}

// report says why a command did not run, and logs a refusal.
func report(err error) int {
	if _, ok := errors.AsType[refusal](err); ok {
		htcep.Log("ContainerLog", "refused: "+err.Error())
	}
	fmt.Fprintf(os.Stderr, "htc-ep: %s\n", err)
	return 1
}

// parseCreate reads the starter's options by name, the image, and the
// command.
func parseCreate(args []string) (map[string][]string, string, []string, error) {
	found := map[string][]string{}
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		name, value, set := strings.Cut(args[0], "=")
		args = args[1:]
		valued, known := options[name]
		if !known || set && !valued {
			return nil, "", nil, refusef("docker create %s is not allowed", name)
		}
		if valued && !set {
			if len(args) == 0 {
				return nil, "", nil, refusef("docker create %s has no value", name)
			}
			value, args = args[0], args[1:]
		}
		found[name] = append(found[name], value)
	}
	if len(args) == 0 {
		return nil, "", nil, refusal("docker create names no image")
	}
	return found, args[0], args[1:], nil
}

// one is the only value of an option, which must match a pattern.
func one(found map[string][]string, name string, pattern *regexp.Regexp) (string, error) {
	values := found[name]
	if len(values) != 1 || !pattern.MatchString(values[0]) {
		return "", refusef("docker create %s %q is not allowed", name, values)
	}
	return values[0], nil
}

var (
	numbers  = regexp.MustCompile(`^[0-9]+:[0-9]+$`)
	absolute = regexp.MustCompile(`^/[^:]*$`)
	megs     = regexp.MustCompile(`^[0-9]+m$`)
	anything = regexp.MustCompile(`(?s)^.+$`)
	shares   = regexp.MustCompile(`^[0-9]+$`)
	cpus     = regexp.MustCompile(`^[0-9,-]+$`)
	hostname = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// sandboxOf is the job's sandbox, the shortest of the volumes, which must all
// be in it.
func sandboxOf(volumes []string) (string, error) {
	shortest := ""
	for i, volume := range volumes {
		path, _, _ := strings.Cut(volume, ":")
		if !sandboxes.MatchString(path) || volume != path+":"+path {
			return "", refusef("docker create --volume %s is not allowed", volume)
		}
		if i == 0 || len(path) < len(shortest) {
			shortest = path
		}
	}
	if shortest == "" || slices.ContainsFunc(volumes, func(v string) bool { return !strings.HasPrefix(v, shortest) }) {
		return "", refusal("the job has no sandbox, or more than one")
	}
	return shortest, nil
}

// userOf is the slot user and its group that a job runs as.
func userOf(found map[string][]string) (string, string, error) {
	both, err := one(found, "--user", numbers)
	if err != nil {
		return "", "", err
	}
	uid, gid, _ := strings.Cut(both, ":")
	if !slotUser(uid) || !slotUser(gid) {
		return "", "", refusef("user %s:%s is not a slot user", uid, gid)
	}
	return uid, gid, nil
}

// job is what a job's container is made of.
type job struct {
	name                              string // of the container
	image, sandbox, workdir, uid, gid string
	cpuset, shares                    string // as the starter gave them, if it did
	memory                            int64  // bytes; 0 for no limit
}

// createCommand is the docker command for a job's container, and what the
// container is made of.
func (w wrapper) createCommand(ctx context.Context, args []string) ([]string, job, error) {
	found, image, command, err := parseCreate(args)
	if err != nil {
		return nil, job{}, err
	}
	network := htcep.Networks[w.setting["JOB_NETWORK"]].Name
	if asked, ok := found["--network"]; !ok || len(asked) != 1 || asked[0] != network {
		return nil, job{}, refusef("a job asked for network %q", asked)
	}
	sandbox, err := sandboxOf(found["--volume"])
	if err != nil {
		return nil, job{}, err
	}
	uid, gid, err := userOf(found)
	if err != nil {
		return nil, job{}, err
	}
	workdir, err := one(found, "--workdir", absolute)
	if err != nil {
		return nil, job{}, err
	}
	if !sandboxes.MatchString(workdir) || !strings.HasPrefix(workdir, sandbox) {
		return nil, job{}, refusef("docker create --workdir %s is not allowed", workdir)
	}
	memory, mib, err := memoryLimit(found)
	if err != nil {
		return nil, job{}, err
	}
	name, err := one(found, "--name", container)
	if err != nil {
		return nil, job{}, err
	}

	j := job{name: name, image: image, sandbox: sandbox, workdir: workdir, uid: uid, gid: gid, memory: mib << 20}
	target, inside, err := w.placement(ctx, j)
	if err != nil {
		return nil, job{}, err
	}

	// The starter passes the NVIDIA driver's devices to a job that has the GPU.
	assigned := slices.Contains(found["--device"], "/dev/nvidiactl")
	out := append([]string{docker, "create"}, w.confinement(assigned)...)
	out = append(out, "--name="+name, "--network="+network, "--memory="+memory, "--memory-swap="+memory,
		"--volume="+sandbox+":"+sandbox, "--workdir="+inside, "--user="+uid+":"+gid)
	if target != "" {
		out = append(out, "--volume="+sandbox+":"+target)
	}
	if network == "chtc-vpn" {
		out = append(out, "--dns=10.77.0.1")
	}
	for _, o := range []struct {
		name    string
		pattern *regexp.Regexp
		keep    *string
	}{{"--cpu-shares", shares, &j.shares}, {"--cpuset-cpus", cpus, &j.cpuset}, {"--hostname", hostname, nil}} {
		if _, ok := found[o.name]; ok {
			value, err := one(found, o.name, o.pattern)
			if err != nil {
				return nil, job{}, err
			}
			out = append(out, o.name+"="+value)
			if o.keep != nil {
				*o.keep = value
			}
		}
	}
	converted := sifimage.IsConverted(image)
	out = append(out, environment(found["-e"], converted, sandbox, target, inside)...)
	if converted {
		out = append(out, apptainerEnvironment(image, workdir)...)
	}
	if folder := filepath.Dir(w.cacheSocket); network != "none" && w.exists(w.cacheSocket) {
		// For a client that takes the value as PELICAN_CLIENT_PREFERREDCACHES
		out = append(out, fmt.Sprintf("--mount=type=bind,source=%s,target=%s,readonly", folder, folder),
			"--env=HTC_EP_PELICAN_CACHE=unix://"+w.cacheSocket+",+")
	}
	if _, ok := found["--entrypoint"]; ok {
		entrypoint, err := one(found, "--entrypoint", anything)
		if err != nil {
			return nil, job{}, err
		}
		if converted {
			// As "apptainer exec": the image's entrypoint, which runs
			// Apptainer's action, runs the command.
			command = append([]string{entrypoint}, command...)
		} else {
			out = append(out, "--entrypoint="+entrypoint)
		}
	}
	local, err := w.jobsImage(image)
	if err != nil {
		return nil, job{}, err
	}
	if target != "" && len(command) > 0 {
		command = append([]string{retarget(command[0], sandbox, target)}, command[1:]...)
	}
	return append(append(out, local), command...), j, nil
}

// memoryLimit is the job's memory, as the starter gives it and in MiB.
func memoryLimit(found map[string][]string) (string, int64, error) {
	memory, err := one(found, "--memory", megs)
	if err != nil {
		return "", 0, err
	}
	mib, err := strconv.ParseInt(strings.TrimSuffix(memory, "m"), 10, 64)
	if err != nil || mib <= 0 || mib > 1<<30 {
		return "", 0, refusef("docker create --memory %s is not allowed", memory)
	}
	return memory, mib, nil
}

// apptainerEnvironment is what Apptainer says of the image in a container:
// its file, in the job's directory, and the file's name.
func apptainerEnvironment(image, workdir string) []string {
	n, ok := sifimage.Parse(image)
	file := n.File
	if n.Path != "" {
		file = path.Base(n.Path)
	}
	if !ok || file == "" {
		return nil
	}
	var out []string
	for _, prefix := range []string{"APPTAINER_", "SINGULARITY_"} {
		out = append(out, "--env="+prefix+"CONTAINER="+workdir+"/"+file, "--env="+prefix+"NAME="+file)
	}
	return out
}

// placement is where a job's directory also goes in its container, from
// its container_target_dir, or "", and where the job starts.
func (w wrapper) placement(ctx context.Context, j job) (target, inside string, err error) {
	if !sifimage.IsConverted(j.image) {
		return "", j.workdir, nil
	}
	if target, err = w.targetDir(ctx, j); err != nil || target == "" {
		return "", j.workdir, err
	}
	return target, target + strings.TrimPrefix(j.workdir, j.sandbox), nil
}

// environment is the options for the job's environment variables, as the
// starter gives them, with the job's directory at target if there is one.
// A .sif job without a HOME of its own gets the directory it starts in.
func environment(variables []string, converted bool, sandbox, target, inside string) []string {
	var out []string
	home := false
	for _, variable := range variables {
		// The NVIDIA runtime takes orders from these.
		if !strings.Contains(variable, "=") || strings.HasPrefix(strings.ToUpper(variable), "NVIDIA_") {
			continue
		}
		if target != "" {
			if scratch, ok := strings.CutPrefix(variable, "_CONDOR_SCRATCH_DIR="); ok {
				out = append(out, "--env=_CONDOR_SCRATCH_DIR_OUTSIDE_CONTAINER="+scratch)
			}
			variable = retarget(variable, sandbox, target)
		}
		out = append(out, "--env="+variable)
		home = home || strings.HasPrefix(variable, "HOME=")
	}
	if converted && !home {
		// As Apptainer gave it, with -H
		out = append(out, "--env=HOME="+inside)
	}
	return out
}

// slotUser is whether a number, in decimal, is that of a slot user or more.
func slotUser(n string) bool {
	n = strings.TrimLeft(n, "0")
	return len(n) > len(firstUID) || len(n) == len(firstUID) && n >= firstUID
}

// confinement are the options that hold every job's container; assigned:
// HTCondor gave the job the GPU.
func (w wrapper) confinement(assigned bool) []string {
	parent, _ := w.read(htcep.Local + "/cgroup-parent")
	out := []string{"--cap-drop=ALL", "--security-opt=no-new-privileges", "--init", "--log-driver=none",
		"--label=org.htcondorproject=True", "--label=" + label, "--pull=never", "--restart=no", "--ipc=private",
		"--pids-limit=8192", "--shm-size=8g", "--oom-score-adj=1000", "--cgroup-parent=" + strings.TrimSpace(parent)}
	return append(out, w.gpuArgs(assigned)...)
}

// gpuArgs are the options that give a job's container the GPU, if this
// container has one: as htcep.GPUArgs.
func (w wrapper) gpuArgs(assigned bool) []string {
	lent := assigned && w.exists("/dev/dxg") && w.gpuShared()
	if !w.exists("/dev/nvidiactl") && !lent {
		return nil
	}
	text, _ := w.read(htcep.Lib + "/gpu-args")
	return strings.Fields(text)
}

// local is what an image is called on this machine.
func (w wrapper) local(image string) (string, error) {
	if image == w.setting["IMAGE"] {
		return image, nil
	}
	if sifimage.IsConverted(image) {
		if _, ok := sifimage.Parse(image); !ok {
			return "", refusef("%.200q is not the name of a converted image", image)
		}
		return ours + image, nil
	}
	if rest, ok := strings.CutPrefix(image, annotated); ok {
		user, rest, _ := strings.Cut(rest, "/")
		name, err := localName(rest)
		return annotated + user + "/" + name, err
	}
	name, err := localName(image)
	return ours + name, err
}

// jobsImage is what the image a job names is called on this machine. A
// user's name for an image is the starter's to look up and tag, not one that
// a job may run from or download.
func (w wrapper) jobsImage(image string) (string, error) {
	if strings.HasPrefix(strings.ToLower(image), annotated) {
		return "", refusef("a job may not name the image %.200q", image)
	}
	return w.local(image)
}

func localName(image string) (string, error) {
	name, err := htcep.LocalName(image)
	if err != nil {
		return "", refusal(err.Error())
	}
	return name, nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// sleep waits, and reports whether it was not stopped.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// output is what a command writes, if it succeeds within its time.
func output(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output() //nolint:gosec // Docker, with a container's name
	return string(out), err
}
