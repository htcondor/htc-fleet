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

// Command testagent is a small stand-in for the htc-zygote agent: it starts
// the components of a rendered release with exactly what release.Component
// expresses, and nothing it does not.
//
//	testagent up RENDERED.json [--token FILE] [--no-gpu] [COMPONENT...]
//	testagent configure RENDERED.json COMPONENT     replace its files; run its reload command
//	testagent stop RENDERED.json COMPONENT [--kill] and remove the jobs it leaves behind
//	testagent down RENDERED.json                    remove everything
//	testagent host IMAGE                            run standard input as root on the Docker host
//
// --no-gpu leaves out the GPU, for a Docker host that has none. A component
// with docker_jobs gets its socket from tests/jobsocket, built for the Docker
// host, which $SPARK_JOBSOCKET names; it runs in the container
// spark-jobsocket-COMPONENT. Containers are called spark-COMPONENT. Files go
// to the Docker host through a container, because that host may be a virtual
// machine.
package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/htcondor/htc-fleet/release"
)

const (
	state     = "/var/lib/spark-agent"
	slice     = "htc.slice"
	sockets   = "/run/htc-zygote/docker" // as htc-zygote's
	jobsMount = "/run/htc-zygote-docker" // release.DockerJobsSocket's directory
)

// exit ends the program with a message, as a failure.
type exit struct{ msg string }

func fail(format string, args ...any) { panic(exit{fmt.Sprintf(format, args...)}) }

func main() {
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(exit)
			if !ok {
				panic(r)
			}
			fmt.Fprintln(os.Stderr, e.msg)
			os.Exit(1)
		}
	}()
	run(os.Args[1:])
}

type options struct {
	token      string
	noGPU      bool
	kill       bool
	components []string
}

const usage = `usage: testagent {up,configure,stop,down,host} release [components ...] [--token TOKEN] [--no-gpu] [--kill]`

func run(args []string) {
	var o options
	fs := flag.NewFlagSet("testagent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.token, "token", "", "")
	fs.BoolVar(&o.noGPU, "no-gpu", false, "")
	fs.BoolVar(&o.kill, "kill", false, "")
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			fmt.Fprintf(os.Stderr, "%s\ntestagent: error: %v\n", usage, err)
			os.Exit(2)
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(positional) < 2 || !slices.Contains([]string{"up", "configure", "stop", "down", "host"}, positional[0]) {
		fmt.Fprintf(os.Stderr, "%s\ntestagent: error: want a command and a release\n", usage)
		os.Exit(2)
	}
	command, file := positional[0], positional[1]
	o.components = positional[2:]
	if command == "host" {
		script, err := io.ReadAll(os.Stdin)
		if err != nil {
			fail("agent: %v", err)
		}
		if said := onHost(file, string(script), nil); said != "" {
			fmt.Println(said)
		}
		return
	}
	data, err := os.ReadFile(file) //nolint:gosec // the release that the test names
	if err != nil {
		fail("agent: %v", err)
	}
	var r release.Release
	if err := json.Unmarshal(data, &r); err != nil {
		fail("agent: %s: %v", file, err)
	}
	switch command {
	case "up":
		up(&r, &o)
	case "down":
		down(&r)
	default:
		if len(o.components) == 0 {
			fail("agent: %s needs a component", command)
		}
		i := slices.IndexFunc(r.Components, func(c release.Component) bool { return c.Name == o.components[0] })
		if i < 0 {
			fail("agent: no component %s", o.components[0])
		}
		c := &r.Components[i]
		if command == "stop" {
			stop(c, o.kill)
		} else {
			putFiles(c.Image, state+"/"+c.Name+"/config", configFiles(c), 0o644)
			docker(true, nil, append([]string{"exec", "spark-" + c.Name}, c.Reload...)...)
		}
	}
}

// docker runs docker with args and returns what it printed, without white
// space at either end. If check is set, a failure ends the program.
func docker(check bool, input []byte, args ...string) string {
	cmd := exec.CommandContext(context.Background(), "docker", args...) //nolint:gosec // the release's own arguments
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		fail("agent: docker: %v", err)
	}
	if check && err != nil {
		line := []rune(strings.Join(args, " "))
		fail("agent: docker %s\n%s", string(line[:min(len(line), 300)]), stderr.String())
	}
	return strings.TrimFunc(stdout.String(), unicode.IsSpace)
}

// onHost runs a shell script as root on the Docker host, whose files are at
// /host.
func onHost(image, script string, data []byte) string {
	return docker(true, data, "run", "--rm", "-i", "--privileged", "--network=host", "--pid=host", "--cgroupns=host",
		"--security-opt=label=disable", "-v", "/:/host", "--entrypoint=bash", image, "-euc", script)
}

// parserKnowsUserns reports whether the Docker host's apparmor_parser parses
// AppArmor 4's rule for user namespaces, as htc-zygote's agent asks. AppArmor
// 3, as in Ubuntu 22.04, does not.
func parserKnowsUserns(image string) bool {
	return onHost(image, `
        [ -d /host/sys/kernel/security/apparmor ] || exit 0
        chroot /host apparmor_parser --skip-kernel-load --skip-cache >/dev/null 2>&1 || echo no`,
		[]byte("profile htc-userns-probe {\n  userns,\n}\n")) != "no"
}

// withoutUserns is the profile without its rules for user namespaces, as
// htc-zygote's agent loads it there.
func withoutUserns(text string) string {
	var b strings.Builder
	for line := range strings.Lines(text) {
		if rule := strings.TrimSpace(line); rule == "userns," || strings.HasPrefix(rule, "userns ") && strings.HasSuffix(rule, ",") {
			continue
		}
		b.WriteString(line)
	}
	return b.String()
}

type file struct {
	content    []byte
	executable bool
}

// putFiles writes files in folder on the Docker host, each replaced by rename.
func putFiles(image, folder string, files map[string]file, mode int64) {
	var data bytes.Buffer
	tw := tar.NewWriter(&data)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		f := files[name]
		h := &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: int64(len(f.content)), Mode: mode, ModTime: time.Unix(0, 0)}
		if f.executable {
			h.Mode = 0o755
		}
		if err := tw.WriteHeader(h); err != nil {
			fail("agent: %v", err)
		}
		if _, err := tw.Write(f.content); err != nil {
			fail("agent: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		fail("agent: %v", err)
	}
	onHost(image, fmt.Sprintf(`
        new=$(mktemp -d /host%s/new.XXXXXX); tar -xf - -C "$new" --no-same-owner -p
        cd "$new"; find . -type f | while read -r f; do
            mkdir -p "/host%s/$(dirname "$f")"; mv "$f" "/host%s/$f"; done
        cd /; rm -rf "$new" `, state, folder, folder), data.Bytes())
}

func configFiles(c *release.Component) map[string]file {
	out := map[string]file{}
	for _, f := range c.Files {
		out[f.Path] = file{[]byte(f.Template), f.Executable}
	}
	return out
}

func start(c *release.Component, o *options) {
	name, image := c.Name, c.Image
	folder := state + "/" + name
	parent := "/" + slice
	if docker(true, nil, "info", "-f", "{{.CgroupDriver}}") == "systemd" {
		parent = slice
	}
	run := []string{"run", "-d", "--name", "spark-" + name, "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--cgroup-parent=" + parent, "--network=" + c.Network}
	for _, capability := range c.CapAdd {
		run = append(run, "--cap-add="+capability)
	}
	for _, device := range c.Devices {
		run = append(run, "--device="+device)
	}
	for _, tmpfs := range c.Tmpfs {
		run = append(run, "--tmpfs="+tmpfs)
	}
	for _, server := range c.DNS {
		run = append(run, "--dns="+server)
	}
	keys := make([]string, 0, len(c.Env))
	for k := range c.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		run = append(run, "-e", k+"="+c.Env[k])
	}
	if c.GPUs && !o.noGPU {
		run = append(run, "--gpus=all")
	}
	if c.HostPID {
		run = append(run, "--pid=host")
	}
	if c.DockerSocket {
		run = append(run, "--mount=type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock")
	}
	if c.WritableCgroup {
		run = append(run, "--security-opt=writable-cgroups=true")
	}
	if c.User != "" {
		run = append(run, "--user="+c.User)
	}
	if c.PidsLimit != 0 {
		run = append(run, fmt.Sprintf("--pids-limit=%d", c.PidsLimit))
	}
	if c.StopTimeoutSeconds != 0 {
		run = append(run, fmt.Sprintf("--stop-timeout=%d", c.StopTimeoutSeconds))
	}
	if c.ShmSizeMB != 0 {
		run = append(run, fmt.Sprintf("--shm-size=%dm", c.ShmSizeMB))
	}
	run = append(run, mounts(c)...)
	if c.Seccomp != "" {
		fail("agent: no component has used a seccomp profile so far; teach me")
	}
	profile := loadAppArmor(c)
	if profile != "" {
		run = append(run, "--security-opt=apparmor="+profile)
	}
	if c.DockerJobs != nil {
		run = append(run, fmt.Sprintf("--mount=type=bind,source=%s,target=%s", serveJobs(c, o, profile), jobsMount),
			"-e", "DOCKER_HOST=unix://"+jobsMount+"/docker.sock")
	}
	if len(c.Files) > 0 {
		putFiles(image, folder+"/config", configFiles(c), 0o644)
		run = append(run, fmt.Sprintf("--mount=type=bind,source=%s/config,target=%s,readonly", folder, c.ConfigDir))
	}
	if c.TokenFile != "" {
		if o.token == "" {
			fail("agent: %s needs --token", name)
		}
		token, err := os.ReadFile(o.token)
		if err != nil {
			fail("agent: %v", err)
		}
		putFiles(image, folder+"/token", map[string]file{path.Base(c.TokenFile): {content: token}}, 0o600)
		onHost(image, fmt.Sprintf("chmod 700 /host%s/token", folder), nil)
		run = append(run, fmt.Sprintf("--mount=type=bind,source=%s/token,target=%s,readonly", folder, path.Dir(c.TokenFile)))
	}
	docker(true, nil, append(append(run, image), c.Command...)...)
}

// mounts are the options for the component's mounts. It makes the sources
// that it may, and leaves out optional ones that are missing.
func mounts(c *release.Component) []string {
	var out []string
	for _, m := range c.Mounts {
		if m.Type == "bind" {
			at := "/host" + m.Source
			if m.Create {
				onHost(c.Image, fmt.Sprintf("[ -e %s ] || mkdir -p -m 755 %s", at, at), nil)
			} else if m.Optional && onHost(c.Image, fmt.Sprintf("[ -e %s ] && echo yes || echo no", at), nil) == "no" {
				continue
			}
		}
		mount := fmt.Sprintf("--mount=type=%s,source=%s,target=%s", m.Type, m.Source, m.Target)
		if m.ReadOnly {
			mount += ",readonly"
		}
		out = append(out, mount)
	}
	return out
}

// loadAppArmor loads the component's AppArmor profile on the Docker host, if
// it has one and the host has AppArmor, and returns its name.
func loadAppArmor(c *release.Component) string {
	if c.AppArmor == "" {
		return ""
	}
	_, after, ok := strings.Cut(c.AppArmor, "\nprofile ")
	fields := strings.Fields(after)
	if !ok || len(fields) == 0 {
		fail("agent: %s: the AppArmor profile has no name", c.Name)
	}
	text := c.AppArmor
	if !parserKnowsUserns(c.Image) {
		text = withoutUserns(text)
	}
	folder := state + "/" + c.Name
	putFiles(c.Image, folder, map[string]file{"apparmor": {content: []byte(text)}}, 0o644)
	loaded := onHost(c.Image, fmt.Sprintf(`
            if [ -d /host/sys/kernel/security/apparmor ]; then
                chroot /host apparmor_parser -r %s/apparmor >&2; echo yes; fi`, folder), nil)
	if loaded == "" {
		return ""
	}
	return fields[0]
}

// serveJobs serves the component's Docker socket, as htc-zygote does, and
// returns its directory on the host.
func serveJobs(c *release.Component, o *options, profile string) string {
	program := os.Getenv("SPARK_JOBSOCKET")
	if program == "" {
		fail("agent: %s has docker_jobs, and SPARK_JOBSOCKET names no tests/jobsocket", c.Name)
	}
	name, image := "spark-jobsocket-"+c.Name, c.Image
	folder := sockets + "/" + c.Name
	docker(false, nil, "rm", "-f", name)
	onHost(image, fmt.Sprintf("mkdir -p -m 700 /host%s; rm -f /host%s/docker.sock", sockets, folder), nil)
	run := []string{"create", "--name", name, "--network=none", "--entrypoint=/jobsocket",
		"--mount=type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock",
		fmt.Sprintf("--mount=type=bind,source=%s,target=%s", sockets, sockets)}
	// It looks at the paths that jobs may mount, where the component has them.
	for _, m := range c.Mounts {
		if m.Type == "bind" && slices.ContainsFunc(c.DockerJobs.Binds, func(b release.JobBind) bool {
			return b.Path == m.Source || strings.HasPrefix(b.Path, m.Source+"/")
		}) {
			run = append(run, fmt.Sprintf("--mount=type=bind,source=%s,target=%s,readonly", m.Source, m.Source))
		}
	}
	run = append(run, image)
	if c.GPUs && !o.noGPU {
		run = append(run, "-gpus")
	}
	if profile != "" {
		run = append(run, "-apparmor", profile)
	}
	docker(true, nil, append(run, "/component.json")...)
	data, err := json.Marshal(c)
	if err != nil {
		fail("agent: %v", err)
	}
	f, err := os.CreateTemp("", "*.json")
	if err != nil {
		fail("agent: %v", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(data); err != nil {
		fail("agent: %v", err)
	}
	if err := f.Close(); err != nil {
		fail("agent: %v", err)
	}
	docker(true, nil, "cp", f.Name(), name+":/component.json")
	docker(true, nil, "cp", program, name+":/jobsocket")
	docker(true, nil, "start", name)
	for range 50 {
		if onHost(image, fmt.Sprintf("[ -S /host%s/docker.sock ] && echo yes || true", folder), nil) == "yes" {
			return folder
		}
		time.Sleep(200 * time.Millisecond)
	}
	fail("agent: no socket for %s\n%s", c.Name, docker(false, nil, "logs", name))
	return ""
}

func stop(c *release.Component, kill bool) {
	name := "spark-" + c.Name
	if kill {
		docker(false, nil, "kill", name)
	} else {
		docker(false, nil, "stop", name)
	}
	docker(false, nil, "rm", "-f", name)
	if c.JobLabel != "" {
		if left := strings.Fields(docker(true, nil, "ps", "-aq", "--filter", "label="+c.JobLabel)); len(left) > 0 {
			docker(true, nil, append([]string{"rm", "-f", "-v"}, left...)...)
		}
	}
	if c.DockerJobs != nil {
		docker(false, nil, "rm", "-f", "spark-jobsocket-"+c.Name)
	}
}

func running(name string) bool {
	return docker(false, nil, "inspect", "-f", "{{.State.Running}}", "spark-"+name) == "true"
}

func up(r *release.Release, o *options) {
	image := r.Components[0].Image
	onHost(image, fmt.Sprintf("mkdir -p -m 700 /host%s; mkdir -p /host/sys/fs/cgroup/%s", state, slice), nil)
	for i := range r.Components {
		c := &r.Components[i]
		for _, dependency := range c.After {
			if !running(dependency) {
				fail("agent: %s waits for %s, which is not running", c.Name, dependency)
			}
		}
		for j := range r.Networks {
			n := &r.Networks[j]
			if n.Name == c.Network || n.After == "" || slices.Contains(c.After, n.After) {
				makeNetwork(n)
			}
		}
		if len(o.components) > 0 && !slices.Contains(o.components, c.Name) {
			continue
		}
		if !running(c.Name) {
			docker(false, nil, "rm", "-f", "spark-"+c.Name)
			start(c, o)
			time.Sleep(time.Second)
			if !running(c.Name) {
				fail("agent: %s did not stay up\n%s", c.Name, docker(false, nil, "logs", "spark-"+c.Name))
			}
		}
	}
}

func makeNetwork(n *release.Network) {
	if docker(true, nil, "network", "ls", "-q", "--filter", "name=^"+n.Name+"$") != "" {
		return
	}
	command := []string{"network", "create", "--label=spark-agent", "-d", n.Driver}
	if n.Subnet != "" {
		command = append(command, "--subnet="+n.Subnet)
	}
	if n.Gateway != "" {
		command = append(command, "--gateway="+n.Gateway)
	}
	keys := make([]string, 0, len(n.Options))
	for k := range n.Options {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		command = append(command, "-o", k+"="+n.Options[k])
	}
	cmd := exec.CommandContext(context.Background(), "docker", append(command, n.Name)...) //nolint:gosec // the release's own arguments
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "agent: network %s: %s\n", n.Name, strings.TrimSpace(stderr.String()))
	}
}

func down(r *release.Release) {
	image := r.Components[0].Image
	for i := len(r.Components) - 1; i >= 0; i-- {
		c := &r.Components[i]
		stop(c, true)
		for _, m := range c.Mounts {
			if m.Type == "volume" {
				docker(false, nil, "volume", "rm", m.Source)
			}
		}
	}
	for _, n := range r.Networks {
		if docker(true, nil, "network", "ls", "-q", "--filter", "name=^"+n.Name+"$", "--filter", "label=spark-agent") != "" {
			docker(false, nil, "network", "rm", n.Name)
		}
	}
	onHost(image, fmt.Sprintf("rm -rf /host%s", state), nil)
}
