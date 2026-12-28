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

package ep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// container is the state of the container's first process.
type container struct {
	*ep
	begun    time.Time
	trapped  atomic.Bool // whether it acts on SIGTERM and SIGINT yet
	stopping atomic.Bool
	stop     chan struct{} // closed when the container is asked to stop
	stopOnce sync.Once

	mu       sync.Mutex
	master   *exec.Cmd
	finished chan struct{} // closed when the master has exited
	code     int           // its status then
	testing  bool          // whether the self-test runs before the master
	leave    bool          // whether to exit once that self-test has ended
}

func say(text string) { fmt.Println("ep: " + text) }

// pause waits, or less if the container is asked to stop meanwhile.
func (c *container) pause(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-c.stop:
	}
}

// loop runs one of the programs here again and again, after each a pause.
func (c *container) loop(name string, every time.Duration) {
	for {
		cmd := exec.CommandContext(context.Background(), c.lib+"/"+name) //nolint:gosec // a fixed program
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		_ = c.children.run(cmd)
		time.Sleep(every)
	}
}

// startMaster starts HTCondor.
func (c *container) startMaster() {
	cmd := exec.CommandContext(context.Background(), "condor_master", "-f")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	finished := make(chan struct{})
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.children.start(cmd); err != nil {
		warn(err)
		c.code = 127
		close(finished)
		c.finished = finished
		return
	}
	c.master, c.finished = cmd, finished
	go func() {
		err := c.children.wait(cmd)
		c.mu.Lock()
		c.code = status(cmd, err)
		c.mu.Unlock()
		close(finished)
	}()
}

// status is how a command ended, as a shell says it.
func status(cmd *exec.Cmd, err error) int {
	if cmd.ProcessState == nil {
		return 127
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	if err != nil && cmd.ProcessState.ExitCode() < 0 {
		return 1
	}
	return cmd.ProcessState.ExitCode()
}

// stopped is what the container does when asked to stop. Asked to stop,
// the startd gives the job a minute to leave. A drain would give it the
// drain's retirement time instead, longer than a stop waits, so the drain is
// cancelled first; the draining file still keeps new jobs away.
func (c *container) stopped() {
	c.mu.Lock()
	master := c.master
	if master == nil && c.testing {
		// The self-test removes what it made when it ends.
		c.leave = true
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if master == nil {
		os.Exit(0)
	}
	if _, err := os.Stat(c.run + "/draining"); err == nil {
		if addr, ok := c.startd(); ok {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			cmd := exec.CommandContext(ctx, "condor_drain", "-cancel", addr) //nolint:gosec // the startd's address
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			_ = c.children.run(cmd)
			cancel()
		}
	}
	_ = master.Process.Signal(syscall.SIGTERM)
	c.stopping.Store(true)
	c.stopOnce.Do(func() { close(c.stop) })
}

// start is the container: it readies Docker and the jobs' files, starts the
// programs that run beside HTCondor, tests what jobs can do, and then runs
// HTCondor until it exits.
func (e *ep) start() int {
	c := &container{ep: e, begun: time.Now(), stop: make(chan struct{})}
	asked := make(chan os.Signal, 1)
	signal.Notify(asked, syscall.SIGTERM, syscall.SIGINT)
	// The first process is not stopped by the signals that it does not
	// handle.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGPIPE)
	htcep.Output = func(cmd *exec.Cmd) ([]byte, error) {
		var out bytes.Buffer
		cmd.Stdout = &out
		err := e.children.run(cmd)
		return out.Bytes(), err
	}
	go e.children.reap()
	go func() {
		for range asked {
			// Until then, the first process ignores them.
			if c.trapped.Load() {
				c.stopped()
			}
		}
	}()

	if err := os.MkdirAll(e.run, 0o755); err != nil { //nolint:gosec // read by HTCondor and the programs
		warn(err)
	} else if err := os.Chmod(e.run, 0o755); err != nil { //nolint:gosec // read by HTCondor and the programs
		warn(err)
	}
	remove(e.run + "/draining")
	if !e.dockerForJobs() {
		return 1
	}
	if err := chown(e.execute, "condor", "condor"); err == nil {
		if err := os.Chmod(e.execute, 0o755); err != nil { //nolint:gosec // the starter's
			warn(err)
		}
	}
	// Jobs' file transfers run in this container, as the slot user.
	if err := os.Chmod(e.logs, 0o750); err != nil { //nolint:gosec // HTCondor's
		warn(err)
	}
	hostname, _ := os.ReadFile(e.hostname)
	uuid, _ := htcep.Read("/proc/sys/kernel/random/uuid")
	limitsSaved := e.configure(hostname, uuid)

	// Everything worth knowing from afar goes to standard output.
	if u, err := user.Lookup("condor"); err == nil {
		if g, err := user.LookupGroup("condor"); err == nil {
			uid, _ := strconv.Atoi(u.Uid)
			gid, _ := strconv.Atoi(g.Gid)
			for _, log := range []string{"ContainerLog", "MemoryLog", "PolicyLog"} {
				install(os.DevNull, filepath.Join(e.logs, log), uid, gid, 0o640)
			}
		}
	}
	remove(e.run + "/logs-started")
	go c.loop("logs", 10*time.Second)
	go c.loop("evict", time.Second)
	c.trapped.Store(true)

	// In the release with the VPN, the broker carries the cache's network,
	// and may carry the jobs' and HTCondor's own connections. The cache's
	// container cannot start before it runs.
	remove(e.shared) // an earlier run's address
	if c.vpnSocket() != "" {
		if fi, err := os.Stat("/usr/local/bin/htc-ccb"); err != nil || fi.Mode()&0o111 == 0 || fi.IsDir() {
			say("this image was built without htc-ccb; there will be no VPN")
		}
		go c.loop("vpn-check", time.Second)
		e.installToken()
		// HTCondor's traffic starts with the master, so not before the
		// guard's rules are in place.
		if _, ok := htcep.BlockedNetworks(); !ok {
			say("waiting for the guard's report")
		}
		for {
			if _, ok := htcep.BlockedNetworks(); ok {
				break
			}
			c.pause(time.Second)
		}
		c.startMaster() // without a startd so far: it and the self-test need what htc-ccb carries
	}

	// The startd is the last to start. The self-test's job and the startd
	// use the VPN, so they wait for it rather than for a timer.
	wait := 20
	for !c.awaitVPN() || !c.selfTest() {
		if c.stopping.Load() {
			break
		}
		if htcep.VPNWaiting() != "" {
			continue // the VPN went away during the test
		}
		say(fmt.Sprintf("this machine is not ready for jobs; trying again in %d s", wait))
		c.pause(time.Duration(wait) * time.Second)
		wait = nextWait(wait)
	}
	if !c.stopping.Load() {
		if !limitsSaved {
			if err := saveLimits(); err != nil {
				warn(err)
			}
		}
		c.awaitCache()
		if appendTo(e.run+"/detected.new", "ReadyDaemons = , STARTD\n") {
			if err := os.Rename(e.run+"/detected.new", e.run+"/detected.conf"); err != nil {
				warn(err)
			}
		}
		c.mu.Lock()
		master, finished := c.master, c.finished
		c.mu.Unlock()
		if master == nil {
			c.startMaster()
		} else {
			select {
			case <-finished:
				fmt.Fprintf(os.Stderr, "ep: kill: (%d) - No such process\n", master.Process.Pid)
			default:
				_ = master.Process.Signal(syscall.SIGHUP)
			}
		}
	}

	return c.finish(2 * time.Second)
}

// finish waits for the master to exit, and is the container's status: the
// master's, unless it exited unseen before the execution point was ready.
// It waits linger more for the last lines of the logs.
func (c *container) finish(linger time.Duration) int {
	c.mu.Lock()
	finished := c.finished
	c.mu.Unlock()
	select {
	case <-finished:
		if !c.stopping.Load() {
			fmt.Fprintln(os.Stderr, "ep: condor_master exited before the execution point was ready")
			return 1
		}
	default:
	}
	<-finished
	c.mu.Lock()
	code := c.code
	c.mu.Unlock()
	say(fmt.Sprintf("condor_master exited with %d", code))
	time.Sleep(linger)
	return code
}

// saveLimits keeps what evict takes from the settings; another in a test.
var saveLimits = htcep.SaveLimits

// configure writes the files that HTCondor's configuration includes, and then
// keeps what evict takes from it: before they exist, the configuration cannot
// be read. It is whether the limits were kept.
func (e *ep) configure(hostname []byte, uuid string) bool {
	write(e.run+"/name.conf", nameConf(hostname, uuid))
	write(e.run+"/detected.conf", "")
	return saveLimits() == nil
}

// nextWait is how long to wait after a failed test, after waiting wait
// seconds.
func nextWait(wait int) int {
	if wait < 150 {
		return wait * 2
	}
	return 300
}

// dockerForJobs readies Docker for HTCondor, which runs docker as the condor
// user, on the socket that htc-zygote serves for jobs. With neither that
// nor the host's socket, as when Docker is too old for jobs, HTCondor finds
// no Docker and runs no jobs that need it. It is false if the socket for
// jobs cannot be used.
func (e *ep) dockerForJobs() bool {
	jobs := isDir(e.jobs)
	if jobs {
		if err := chown(e.jobs, "", "condor"); err != nil {
			return false
		}
		if err := os.Chmod(e.jobs, 0o750); err != nil { //nolint:gosec // for the condor group
			warn(err)
			return false
		}
		if err := symlink(e.jobs+"/docker.sock", e.sock); err != nil {
			warn(err)
			return false
		}
	}
	if fi, err := os.Stat(e.sock); !jobs && (err != nil || fi.Mode()&os.ModeSocket == 0) {
		say("no Docker for jobs here")
		return true
	}
	for !e.children.quiet("docker", "info") {
		say("waiting for Docker")
		time.Sleep(5 * time.Second)
	}
	if !jobs {
		e.hostDockerGroup()
	}
	// One cgroup for all jobs, which evict can kill in one step
	var out bytes.Buffer
	cmd := exec.CommandContext(context.Background(), "docker", "info", "-f", "{{.CgroupDriver}}")
	cmd.Stdout, cmd.Stderr = &out, os.Stderr
	_ = e.children.run(cmd)
	parent := "/htc.slice/htc-jobs.slice\n"
	if bytes.Equal(bytes.TrimRight(out.Bytes(), "\n"), []byte("systemd")) {
		parent = "htc-jobs.slice\n"
	}
	write(e.run+"/cgroup-parent", parent)
	return true
}

// hostDockerGroup puts the condor user in the group of the host's own
// socket, with docker_socket.
func (e *ep) hostDockerGroup() {
	gid := ""
	if fi, err := os.Lstat(e.sock); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			gid = strconv.FormatUint(uint64(st.Gid), 10)
		}
	}
	group := ""
	if g, err := user.LookupGroupId(gid); err == nil {
		group = g.Name
	}
	if group == "" {
		group = "hostdocker"
		e.children.loud("groupadd", "-g", gid, group)
	}
	e.children.loud("usermod", "-aG", group, "condor")
}

// vpnSocket is where the VPN's broker takes the Docker driver's connections,
// or "" if this release has no VPN. Until the configuration can be read, it
// waits; the container exits if it is asked to stop meanwhile.
func (c *container) vpnSocket() string {
	for said := false; ; said = true {
		if socket, ok := c.configValue("CCB_VPN_SOCKET"); ok {
			return socket
		}
		if !said {
			say("HTCondor's configuration cannot be read; trying again every 5 s")
		}
		c.pause(5 * time.Second)
	}
}

// awaitVPN waits for the VPN, and is false if the container is asked to
// stop meanwhile.
func (c *container) awaitVPN() bool {
	said, next := "", 0
	for {
		why := htcep.VPNWaiting()
		if why == "" {
			break
		}
		if c.stopping.Load() {
			return false
		}
		if now := int(time.Since(c.begun).Seconds()); why != said || now >= next {
			text := "waiting for the VPN: " + why
			if hop, _ := c.configValue("CCB_OUTBOUND_NEXT_HOP"); hop != "" {
				text += " (" + hop + ")"
			}
			say(text)
			said, next = why, now+300
		}
		c.pause(time.Second)
	}
	if said != "" {
		say("the VPN is ready")
	}
	return true
}

// selfTest runs the self-test, which writes what it found for HTCondor. If
// the container was asked to stop while it ran, the container exits.
func (c *container) selfTest() bool {
	c.mu.Lock()
	c.testing = c.master == nil
	c.mu.Unlock()
	passed := c.runSelfTest()
	c.mu.Lock()
	c.testing = false
	leave := c.leave
	c.mu.Unlock()
	if leave {
		os.Exit(0)
	}
	return passed
}

func (c *container) runSelfTest() bool {
	out, err := os.Create(c.run + "/detected.new") //nolint:gosec // a fixed file
	if err != nil {
		warn(err)
		return false
	}
	defer func() { _ = out.Close() }()
	cmd := exec.CommandContext(context.Background(), c.lib+"/self-test") //nolint:gosec // a fixed program
	cmd.Stdout, cmd.Stderr = out, os.Stderr
	return c.children.run(cmd) == nil
}

var cacheSize = regexp.MustCompile(`^[1-9]`)
var cacheReady = regexp.MustCompile(`(?m)^SizeMb = [1-9]`)

// awaitCache gives the Pelican cache a minute to start: the startd counts
// its disk if it runs when the startd starts.
func (c *container) awaitCache() {
	size, _ := c.configValue("HTC_EP_PELICAN_CACHE_SIZE")
	if size == "" {
		size = "0"
	}
	if !cacheSize.MatchString(size) {
		return
	}
	for left := 60; ; left-- {
		if status, _ := htcep.Read(c.cache); cacheReady.MatchString(status) || left <= 0 {
			return
		}
		if c.stopping.Load() {
			return
		}
		c.pause(time.Second)
	}
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// remove removes a file, if it is there.
func remove(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		warn(err)
	}
}

// write writes a file, as a shell's redirection does.
func write(path, text string) {
	if err := os.WriteFile(path, []byte(text), 0o666); err != nil { //nolint:gosec // read by HTCondor
		warn(err)
	}
}

// appendTo adds to a file, and reports whether it could.
func appendTo(path, text string) bool {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666) //nolint:gosec // read by HTCondor
	if err == nil {
		_, err = f.WriteString(text)
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		warn(err)
		return false
	}
	return true
}

// chown gives a file to a user and a group; with no user, only to the group.
func chown(path, owner, group string) error {
	uid := -1
	if owner != "" {
		u, err := user.Lookup(owner)
		if err != nil {
			warn(err)
			return err
		}
		uid, _ = strconv.Atoi(u.Uid)
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		warn(err)
		return err
	}
	gid, _ := strconv.Atoi(g.Gid)
	if err := os.Chown(path, uid, gid); err != nil {
		warn(err)
		return err
	}
	return nil
}

// symlink makes a link, in place of any file or link that has the name. A
// link into a directory goes in it.
func symlink(target, link string) error {
	if fi, err := os.Lstat(link); err == nil && fi.IsDir() {
		link = filepath.Join(link, filepath.Base(target))
	}
	temp := link + ".new"
	_ = os.Remove(temp)
	if err := os.Symlink(target, temp); err != nil {
		return err
	}
	if err := os.Rename(temp, link); err != nil {
		_ = os.Remove(temp)
		return err
	}
	return nil
}
