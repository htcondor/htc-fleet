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

// Package ep is the execution point's container: what runs as its first
// process, and the commands that the agent gives it.
//
//	ep          start the container's programs and HTCondor
//	ep drain    take no more jobs; the one running may finish
//	ep idle     succeed once drained and no job is left
//	ep reload   read changed settings
//	ep report   what jobs have and do, and why none may start
package ep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// ep is the container, and where it keeps its files.
type ep struct {
	lib      string // the programs
	run      string // what this container writes when it starts
	execute  string // the jobs' sandboxes
	sock     string // where HTCondor finds Docker
	jobs     string // the socket for jobs that htc-zygote serves, if it does
	logs     string // HTCondor's logs
	proc1    string // the container's log, as the first process writes it
	hostname string // the host's name
	token    string // the pool's token
	shared   string // the shared port's address
	cache    string // the Pelican cache's status

	children *children
}

func defaults() *ep {
	return &ep{ //nolint:gosec // the token's file, not a token
		lib:      htcep.Lib,
		run:      htcep.Local,
		execute:  htcep.Execute,
		sock:     "/var/run/docker.sock",
		jobs:     "/run/htc-zygote-docker",
		logs:     htcep.Logs,
		proc1:    "/proc/1/fd/1",
		hostname: "/host/hostname",
		token:    "/etc/condor/tokens.d/pool",
		shared:   "/var/lock/condor/shared_port_ad",
		cache:    filepath.Dir(htcep.CacheSocket) + "/status",
		children: newChildren(),
	}
}

// Main runs a command, or with none the container.
func Main(args []string) int {
	e := defaults()
	command := ""
	if len(args) > 0 {
		command = args[0]
	}
	switch command {
	case "drain":
		return e.drain()
	case "idle":
		return e.idle()
	case "reload":
		return e.reload()
	case "report":
		return e.report()
	case "token":
		return e.installToken()
	case "":
		return e.start()
	}
	fmt.Fprintln(os.Stderr, "usage: ep [drain|idle|reload|report]")
	return 2
}

// configValue is a knob of HTCondor's configuration, "" if it is not set,
// and false if the configuration cannot be read.
func (e *ep) configValue(name string) (string, bool) {
	found, err := htcep.Config()
	if err != nil {
		warn(err)
		return "", false
	}
	return found[strings.ToUpper(name)], true
}

// startd is the startd's own address, which needs no central manager.
func (e *ep) startd() (string, bool) {
	path, ok := e.configValue("STARTD_ADDRESS_FILE")
	if !ok || path == "" {
		return "", false
	}
	text, err := os.ReadFile(path) //nolint:gosec // HTCondor's file
	if err != nil {
		return "", false
	}
	first, _, _ := strings.Cut(string(text), "\n")
	return first, strings.HasPrefix(first, "<")
}

func (e *ep) drain() int {
	path := e.run + "/draining"
	if err := touch(path); err != nil {
		warn(err)
		return 1
	}
	// HTCondor drains the machine too, so that its slots say so and a
	// running job keeps the retirement time that the policy gives it. A
	// second request is refused while the first goes on; the file above
	// stops new jobs whatever happens here. What happens goes to the
	// container's log, which htc-zygote keeps.
	addr, ok := e.startd()
	if !ok {
		e.tell("the startd's address is not known, so HTCondor was not asked to drain")
		return 0
	}
	var out bytes.Buffer
	cmd := exec.CommandContext(context.Background(), "condor_drain", "-graceful", "-reason", "the execution point is being replaced", addr) //nolint:gosec // the startd's address
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	text := strings.TrimRight(out.String(), "\n")
	if err != nil && text == "" {
		text = err.Error()
	}
	switch {
	case err == nil:
		e.tell("HTCondor drains the machine")
	case !strings.Contains(text, "Draining already in progress"):
		e.tell("condor_drain: " + text)
	}
	return 0
}

// tell writes a line to the container's log.
func (e *ep) tell(text string) {
	f, err := os.OpenFile(e.proc1, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666) //nolint:gosec // the container's log
	if err != nil {
		warn(err)
		return
	}
	_, _ = f.WriteString("ep: " + text + "\n")
	_ = f.Close()
}

func (e *ep) idle() int {
	// The startd learns of the drain within a few seconds.
	path := e.run + "/draining"
	if _, err := os.Stat(path); err != nil {
		return 1
	}
	fi, err := os.Lstat(path)
	if err != nil || time.Now().Unix()-fi.ModTime().Unix() < 15 || running("condor_starter") {
		return 1
	}
	return 0
}

func (e *ep) reload() int {
	if fi, err := os.Stat(e.run + "/tokens"); err == nil && fi.IsDir() {
		e.installToken()
	}
	// What evict keeps of the settings stays as it was if they cannot be
	// read; the agent then tries again.
	err := htcep.SaveLimits()
	signalAll("condor_master", syscall.SIGHUP) // which tells the others; before it runs there is nothing to reload
	if err != nil {
		warn(err)
		return 1
	}
	return 0
}

func (e *ep) report() int {
	path := e.lib + "/report"
	err := syscall.Exec(path, []string{path}, os.Environ()) //nolint:gosec // a fixed program
	warn(fmt.Errorf("%s: %w", path, err))
	if errors.Is(err, fs.ErrNotExist) {
		return 127
	}
	return 126
}

// installToken gives the pool's token to htc-ccb, which shows it to its peer
// and does not run as root.
func (e *ep) installToken() int {
	u, err := user.Lookup("condor")
	if err != nil {
		warn(err)
		return 1
	}
	g, err := user.LookupGroup("condor")
	if err != nil {
		warn(err)
		return 1
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(g.Gid)
	dir := e.run + "/tokens"
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // made private below
		warn(err)
		return 1
	}
	if err := os.Chown(dir, uid, gid); err != nil {
		warn(err)
		return 1
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory
		warn(err)
		return 1
	}
	if !install(e.token, dir+"/new", uid, gid, 0o600) {
		return 1
	}
	if err := os.Rename(dir+"/new", dir+"/pool"); err != nil {
		warn(err)
		return 1
	}
	return 0
}

// install copies a file, and gives the copy an owner and a mode before
// anything is written to it. What was at the destination is replaced, not
// written through, as install(1) does.
func install(from, to string, uid, gid int, mode os.FileMode) bool {
	text, err := os.ReadFile(from) //nolint:gosec // a fixed file
	if err != nil {
		warn(err)
		return false
	}
	if err := os.Remove(to); err != nil && !errors.Is(err, fs.ErrNotExist) {
		warn(err)
		return false
	}
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // a fixed file
	if err != nil {
		warn(err)
		return false
	}
	err = f.Chown(uid, gid)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		_, err = f.Write(text)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		warn(err)
		return false
	}
	return true
}

// touch makes a file if there is none, and gives it this time.
func touch(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o666) //nolint:gosec // a fixed file
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	now := time.Now()
	return os.Chtimes(path, now, now)
}

// warn says on standard error what could not be done.
func warn(err error) { fmt.Fprintf(os.Stderr, "ep: %v\n", err) }

// processes are the numbers of the processes with a name, as the kernel
// shortens it.
func processes(name string) []int {
	paths, _ := filepath.Glob("/proc/[0-9]*/comm")
	var found []int
	for _, p := range paths {
		comm, ok := htcep.Read(p)
		if !ok || strings.TrimSuffix(comm, "\n") != name {
			continue
		}
		if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(p))); err == nil && pid != os.Getpid() {
			found = append(found, pid)
		}
	}
	return found
}

// running is whether a process with a name is running.
func running(name string) bool { return len(processes(name)) > 0 }

// signalAll signals each process with a name.
func signalAll(name string, sig syscall.Signal) {
	for _, pid := range processes(name) {
		_ = syscall.Kill(pid, sig)
	}
}

// nameConf is the configuration that names this execution point: after the
// host, so that the pool sees the same name each time the container is
// replaced, and with a private network of its own, so that the daemons in
// this container reach each other directly and all others go through CCB.
func nameConf(hostname []byte, uuid string) string {
	kept := bytes.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' || 'a' <= r && r <= 'z' || '0' <= r && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return -1
	}, hostname)
	name, _, _ := strings.Cut(string(kept), ".")
	if name == "" {
		name = "spark"
	}
	return "NETWORK_HOSTNAME = " + name + "-scavenge\nPRIVATE_NETWORK_NAME = spark-" + strings.TrimRight(uuid, "\n") + "\n"
}
