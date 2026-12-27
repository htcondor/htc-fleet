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
	"unicode"
	"unicode/utf8"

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

// configValue is a knob of HTCondor's configuration, or "".
func (e *ep) configValue(name string) string {
	var out bytes.Buffer
	cmd := exec.CommandContext(context.Background(), "condor_config_val", name) //nolint:gosec // a knob's name
	cmd.Stdout = &out
	_ = e.children.run(cmd)
	return strings.TrimRight(out.String(), "\n")
}

// startd is the startd's own address, which needs no central manager.
func (e *ep) startd() (string, bool) {
	text, err := os.ReadFile(e.configValue("STARTD_ADDRESS_FILE"))
	if err != nil {
		return "", false
	}
	first, _, _ := strings.Cut(string(text), "\n")
	return first, strings.HasPrefix(first, "<")
}

func (e *ep) drain() int {
	path := e.run + "/draining"
	if err := touch(path); err != nil {
		complain("touch", "cannot touch", path, err)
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
	if _, failed := errors.AsType[*exec.ExitError](err); err != nil && !failed {
		text = "condor_drain: command not found"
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
		fmt.Fprintf(os.Stderr, "ep: %s: %s\n", e.proc1, strerror(err))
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
	htcep.SaveLimits()
	signalAll("condor_master", syscall.SIGHUP) // which tells the others; before it runs there is nothing to reload
	return 0
}

func (e *ep) report() int {
	path := e.lib + "/report"
	err := syscall.Exec(path, []string{path}, os.Environ()) //nolint:gosec // a fixed program
	fmt.Fprintf(os.Stderr, "ep: %s: %s\n", path, strerror(err))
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
		fmt.Fprintln(os.Stderr, "install: invalid user 'condor'")
		return 1
	}
	g, err := user.LookupGroup("condor")
	if err != nil {
		fmt.Fprintln(os.Stderr, "install: invalid group 'condor'")
		return 1
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(g.Gid)
	dir := e.run + "/tokens"
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // made private below
		complain("install", "cannot create directory", dir, err)
		return 1
	}
	if err := os.Chown(dir, uid, gid); err != nil {
		complain("install", "cannot change ownership of", dir, err)
		return 1
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory
		complain("install", "cannot change permissions of", dir, err)
		return 1
	}
	if !install(e.token, dir+"/new", uid, gid, 0o600) {
		return 1
	}
	if err := os.Rename(dir+"/new", dir+"/pool"); err != nil {
		fmt.Fprintf(os.Stderr, "mv: cannot move '%s' to '%s': %s\n", dir+"/new", dir+"/pool", strerror(err))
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
		complain("install", "cannot stat", from, err)
		return false
	}
	if err := os.Remove(to); err != nil && !errors.Is(err, fs.ErrNotExist) {
		complain("install", "cannot remove", to, err)
		return false
	}
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // a fixed file
	if err != nil {
		complain("install", "cannot create regular file", to, err)
		return false
	}
	for _, step := range []struct {
		what string
		do   func() error
	}{
		{"cannot change ownership of", func() error { return f.Chown(uid, gid) }},
		{"cannot change permissions of", func() error { return f.Chmod(mode) }},
		{"error writing", func() error { _, err := f.Write(text); return err }},
		{"error writing", f.Close},
	} {
		if err := step.do(); err != nil {
			_ = f.Close()
			complain("install", step.what, to, err)
			return false
		}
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

// complain says on standard error what a tool could not do.
func complain(tool, what, path string, err error) {
	fmt.Fprintf(os.Stderr, "%s: %s '%s': %s\n", tool, what, path, strerror(err))
}

// strerror is the system's description of an error.
func strerror(err error) string {
	errno, ok := errors.AsType[syscall.Errno](err)
	if !ok {
		return err.Error()
	}
	text := errno.Error()
	r, n := utf8.DecodeRuneInString(text)
	return string(unicode.ToUpper(r)) + text[n:]
}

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
