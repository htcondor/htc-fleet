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

// Package cache keeps public objects of the OSDF that jobs download on this
// machine, in a Pelican cache.
//
// Jobs' clients connect to the door, a Unix socket, and the door to
// Pelican's own socket, which only this container has. The door answers for
// one public object at a time. The cache starts Pelican again whenever it
// ends, and deletes what the cache holds when the disk it was given is used
// up. It does not end itself: without a cache the machine works as well, and
// jobs download from elsewhere.
package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

const (
	conf = "/etc/htc-ep/cache"
	data = "/var/lib/htc-ep-pelican" // the volume, and the only place Pelican writes to

	check      = 5 * time.Second   // between looks at the free space
	measure    = 30 * time.Second  // between looks at what the cache uses
	silent     = 180 * time.Second // without an answer after which Pelican is started again
	firstPause = 10                // seconds before Pelican is started again: at first,
	lastPause  = 300               // and at most
	least      = 1024              // MB; a smaller cache is not worth its downloads
	margin     = 2048              // MB above RESERVED_DISK below which the cache lets go of everything
)

// guardReport is the copy of the guard's report, the only part of
// htcep.Shared in this container.
var guardReport = htcep.Shared + "/firewall/guard"

// errStopped ends the cache.
var errStopped = errors.New("stopped")

// Cache runs Pelican as a cache, and starts it again whenever it ends.
type Cache struct {
	size, reserved int64 // MB

	data   string // where Pelican keeps everything
	socket string // Pelican's own socket
	status string // what the cache reports
	door   string // where clients connect
	out    io.Writer

	check, measure time.Duration
	probe          time.Duration // that Pelican may take to answer whether it runs
	sleep          func(time.Duration) error
	freeMB         func(string) (int64, error)
	usedMB         func(string) int64
	guarded        func() bool
	uptime         func() float64

	entrance *Door
	answered time.Time

	mu      sync.Mutex
	child   *child
	stopped bool
	quit    chan struct{}
}

// child is Pelican, running.
type child struct {
	cmd  *exec.Cmd
	done chan struct{} // closed when it has ended
	code int           // its exit code then, negative for a signal
}

func newCache(size, reserved int64) *Cache {
	c := &Cache{
		size: size, reserved: reserved,
		data:   data,
		socket: filepath.Join(data, "run", "pelican.sock"),
		status: statusPath(),
		door:   htcep.CacheSocket,
		out:    os.Stdout,
		check:  check, measure: measure, probe: probe,
		freeMB: freeMB, usedMB: usedMB,
		guarded: func() bool {
			_, ok := htcep.BlockedNetworksAt(guardReport)
			return ok
		},
		uptime: htcep.Uptime,
		quit:   make(chan struct{}),
	}
	c.sleep = func(d time.Duration) error {
		select {
		case <-time.After(d):
			return nil
		case <-c.quit:
			return errStopped
		}
	}
	return c
}

func statusPath() string { return filepath.Join(filepath.Dir(htcep.CacheSocket), "status") }

func (c *Cache) say(text string) { _, _ = fmt.Fprintf(c.out, "cache: %s\n", text) }

// settings are the size of the cache and what is reserved for the owner, in
// MB, and whether the configuration has both.
func settings(text string) (size, reserved int64, ok bool) {
	found := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		if name, value, ok := strings.Cut(line, "="); ok {
			found[name] = value
		}
	}
	s, ok1 := found["SIZE"]
	r, ok2 := found["RESERVED_DISK"]
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	size, ok1 = megabytes(s)
	reserved, ok2 = megabytes(r)
	return size, reserved, ok1 && ok2
}

// megabytes reads an integer, as large as it may usefully be.
func megabytes(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	const most = 1 << 60
	return max(-most, min(n, most)), true
}

// configuration is Pelican's own configuration. JSON is YAML as well.
func configuration(dir string, sizeMB int64) []byte {
	at := func(names ...string) string { return filepath.Join(append([]string{dir}, names...)...) }
	type obj = map[string]any
	b, err := json.MarshalIndent(obj{
		"Federation": obj{"DiscoveryUrl": "https://" + htcep.Federation()},
		"Logging":    obj{"Level": "warning"},
		"RuntimeDir": at("run"),
		"LocalCache": obj{"RunLocation": at("run", "cache"), "DataLocation": at("objects"), "Socket": at("run", "pelican.sock"),
			"Size": fmt.Sprintf("%dMB", sizeMB)},
		// Use the federation's caches as any client does, not its origins.
		"Cache": obj{"EnableSiteLocalMode": true},
		// It wants a web server, which nothing uses.
		"Server": obj{"WebHost": "127.0.0.1", "WebPort": 8444, "Hostname": "localhost",
			"ExternalWebUrl": "https://localhost:8444", "EnableUI": false, "DbLocation": at("etc", "server.sqlite")},
		"Monitoring": obj{"DataLocation": at("run", "monitoring"), "EnablePrometheus": false},
		"Shoveler":   obj{"Enable": false},
	}, "", " ")
	if err != nil {
		panic(err) // strings, numbers and booleans only
	}
	return b
}

// start starts Pelican with room for so many MB.
func (c *Cache) start(room int64) error {
	for _, name := range []string{"home", "etc", "run", "objects"} {
		if err := os.MkdirAll(filepath.Join(c.data, name), 0o700); err != nil {
			return err
		}
	}
	path := filepath.Join(c.data, "etc", "pelican.yaml")
	if err := os.WriteFile(path, configuration(c.data, room), 0o600); err != nil {
		return err
	}
	cmd := exec.CommandContext(context.Background(), "pelican-server", "serve", "--module", "localcache", "--config", path) //nolint:gosec // our own configuration file
	cmd.Env = append(os.Environ(), "HOME="+filepath.Join(c.data, "home"), "XDG_RUNTIME_DIR="+filepath.Join(c.data, "run"), "GOMEMLIMIT=1GiB")
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = w, w
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		_ = r.Close()
		_ = w.Close()
		return errStopped
	}
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		c.mu.Unlock()
		_ = r.Close()
		return err
	}
	ch := &child{cmd: cmd, done: make(chan struct{})}
	c.child = ch
	c.mu.Unlock()
	go func() {
		defer func() { _ = r.Close() }()
		forward(r, c.out)
	}()
	go func() {
		ch.code = exitCode(cmd.Wait())
		close(ch.done)
	}()
	c.entrance.room.setSize(room << 20)
	if err := c.report(room, c.usedMB(c.data), false); err != nil {
		return err
	}
	c.answered = time.Now()
	return nil
}

// exitCode is the exit code of a process that has ended, negative for the
// signal that ended it.
func exitCode(err error) int {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return 0
	}
	if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal())
	}
	return exit.ExitCode()
}

// stop stops Pelican: SIGTERM, and SIGKILL after 10 seconds.
func (c *Cache) stop() {
	c.mu.Lock()
	ch := c.child
	c.child = nil
	c.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case <-ch.done:
		return
	default:
	}
	_ = ch.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-ch.done:
	case <-time.After(10 * time.Second):
		_ = ch.cmd.Process.Kill()
		<-ch.done
	}
}

// shutdown stops Pelican for good.
func (c *Cache) shutdown() {
	c.mu.Lock()
	if !c.stopped {
		c.stopped = true
		close(c.quit)
	}
	c.mu.Unlock()
	c.stop()
}

// watch waits until Pelican ends or must. It says why, whether to delete
// what Pelican holds, and whether it was ready.
func (c *Cache) watch(ch *child, room int64) (why string, del, ready bool, err error) {
	var due time.Time
	var used int64
	for {
		select {
		case <-ch.done:
			return fmt.Sprintf("Pelican ended with code %d", ch.code), false, ready, nil
		case <-time.After(c.check):
		case <-c.quit:
			return "", false, ready, errStopped
		}
		now := time.Now()
		if !now.Before(due) {
			due, used = now.Add(c.measure), c.usedMB(c.data)
			if used > room+room/20 {
				return fmt.Sprintf("the cache uses %d MB, more than its %d MB; deleting what it holds", used, room), true, ready, nil
			}
		}
		free, err := c.freeMB(c.data)
		if err != nil {
			return "", false, ready, err
		}
		if free < c.reserved+margin {
			return fmt.Sprintf("only %d MB of disk are free; deleting what the cache holds", free), true, ready, nil
		}
		// Pelican refuses OPTIONS, and that is an answer.
		if c.answers() {
			c.answered = now
			if !ready {
				c.say(fmt.Sprintf("ready, with %d MB", room))
			}
			ready = true
		} else if now.Sub(c.answered) > silent {
			return "Pelican does not answer", false, ready, nil
		}
		if err := c.report(room, used, ready); err != nil {
			return "", false, ready, err
		}
	}
}

// answers is whether Pelican answers a request within probe.
func (c *Cache) answers() bool {
	ctx, cancel := context.WithTimeout(context.Background(), c.probe)
	defer cancel()
	_, _, err := ask(ctx, c.entrance.client, http.MethodOptions, "/", nil)
	return err == nil
}

// run runs Pelican again and again. It returns what keeps it from going on.
func (c *Cache) run() error {
	if err := os.MkdirAll(filepath.Dir(c.socket), 0o700); err != nil {
		return err
	}
	if c.entrance == nil {
		d, err := Listen(c.door, c.socket)
		if err != nil {
			return err
		}
		c.entrance = d
		go d.Serve()
	}
	pause := int64(firstPause)
	said := ""
	for {
		used := c.usedMB(c.data)
		free, err := c.freeMB(c.data)
		if err != nil {
			return err
		}
		if used != 0 && (used > c.size || free < c.reserved+margin) {
			if err := empty(c.data); err != nil {
				return err
			}
			used = c.usedMB(c.data)
			if free, err = c.freeMB(c.data); err != nil {
				return err
			}
		}
		room := htcep.CacheRoom(c.size, c.reserved, free, used)
		why := ""
		if !c.guarded() {
			why = "the firewall is not in place"
		} else if room < least || free < c.reserved+margin {
			why = fmt.Sprintf("there is room for %d MB, with %d MB free and %d MB reserved", room, free, c.reserved)
		}
		if why != "" {
			if err := c.report(0, used, false); err != nil {
				return err
			}
			if why != said {
				c.say("not started: " + why)
			}
			said = why
			if err := c.sleep(c.check); err != nil {
				return err
			}
			continue
		}
		said = ""
		if err := c.start(room); err != nil {
			return err
		}
		c.mu.Lock()
		ch := c.child
		c.mu.Unlock()
		if ch == nil {
			return errStopped
		}
		why, del, wasReady, err := c.watch(ch, room)
		if err != nil {
			return err
		}
		c.stop()
		if wasReady {
			pause = firstPause
		}
		if del {
			if err := empty(c.data); err != nil {
				return err
			}
		}
		if err := c.report(0, c.usedMB(c.data), false); err != nil {
			return err
		}
		c.say(fmt.Sprintf("%s; starting again in %d s", why, pause))
		if err := c.sleep(time.Duration(pause) * time.Second); err != nil {
			return err
		}
		pause = min(pause*2, lastPause)
	}
}

// report writes what the cache may take and has, for the reservation on
// the startd's disk. SizeMb is 0 while Pelican does not run. Device says
// which file system the objects are on.
func (c *Cache) report(size, used int64, ready bool) error {
	dev, err := device(c.data)
	if err != nil {
		return err
	}
	r := "False"
	if ready {
		r = "True"
	}
	now := strconv.FormatFloat(c.uptime(), 'f', -1, 64)
	text := fmt.Sprintf("Time = %s\nSizeMb = %d\nUsedMb = %d\nReady = %s\nDevice = %d\n", now, size, used, r, dev)
	if err := os.WriteFile(c.status+".new", []byte(text), 0o666); err != nil { //nolint:gosec // other components read the status
		return err
	}
	return os.Rename(c.status+".new", c.status)
}

// empty deletes what is in a folder.
func empty(folder string) error {
	entries, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	for _, e := range entries {
		path := filepath.Join(folder, e.Name())
		if e.IsDir() {
			_ = os.RemoveAll(path)
		} else if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

// clearOld deletes what an earlier cache left.
func clearOld(door, status, folder string) error {
	for _, path := range []string{door, status} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return empty(folder)
}

// usedMB is what the files in a folder take up on the disk.
func usedMB(folder string) int64 {
	var total int64
	_ = filepath.WalkDir(folder, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil { // not if evicted meanwhile
			total += blocks(fi) * 512
		}
		return nil
	})
	return total >> 20
}

// Main runs the cache, if this machine has one, until SIGTERM or SIGINT.
func Main([]string) int {
	text, _ := os.ReadFile(conf)
	size, reserved, found := settings(string(text))
	_, lookErr := exec.LookPath("pelican-server")
	signals := make(chan os.Signal, 1)
	if !found || size <= 0 || lookErr != nil {
		if err := clearOld(htcep.CacheSocket, statusPath(), data); err != nil {
			fmt.Fprintf(os.Stderr, "cache: %v\n", err)
			return 1
		}
		signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
		switch {
		case !found:
			fmt.Println("cache: off: this machine is not configured")
		case size <= 0:
			fmt.Println("cache: off")
		default:
			fmt.Println("cache: off: this image has no pelican-server")
		}
		<-signals
		return 0
	}
	c := newCache(size, reserved)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	c.supervise(signals)
	return 0
}

// supervise runs Pelican until stop has a value, then stops it and reports
// that it does not run.
func (c *Cache) supervise(stop <-chan os.Signal) {
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			err := c.run()
			if errors.Is(err, errStopped) {
				return
			}
			// Such as a full disk.
			c.stop()
			_ = c.report(0, c.usedMB(c.data), false)
			c.say(fmt.Sprintf("%v; starting again in %d s", err, lastPause))
			if c.sleep(lastPause*time.Second) != nil {
				return
			}
		}
	}()
	<-stop
	c.shutdown()
	<-finished
	if err := c.report(0, c.usedMB(c.data), false); err != nil {
		c.say(err.Error())
	}
}

// ReserveMain writes, as HTCondor configuration, the MB that the Pelican
// cache may still take, which the startd keeps off the disk that it offers.
// HTCondor runs it each time it reads its configuration, so that a startd
// that starts again counts the cache as it is then.
func ReserveMain([]string) int {
	reserve(os.Stdout)
	return 0
}

func reserve(w io.Writer) {
	status, _ := htcep.Read(statusPath())
	dev, err := device(htcep.Execute)
	_, _ = fmt.Fprintf(w, "PelicanCacheUnfilled = %d\n", reservation(status, htcep.Fresh(status, 30), doorAnswers, dev, err == nil))
}

// reservation is what unfilled says of a status, unless the status is old and
// the door does not answer: then it was left by a cache that was stopped
// before it could say so.
func reservation(status string, fresh bool, answers func() bool, dev uint64, devKnown bool) int64 {
	if !fresh && !answers() {
		return 0
	}
	return unfilled(status, dev, devKnown)
}

// doorAnswers is whether the cache's door takes connections, as it does while
// the cache runs, whether or not Pelican answers.
var doorAnswers = func() bool {
	dialer := net.Dialer{Timeout: time.Second}
	c, err := dialer.DialContext(context.Background(), "unix", htcep.CacheSocket)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

var statusLine = regexp.MustCompile(`(?m)^(SizeMb|UsedMb|Device) = (\d+)$`)

// unfilled is the MB that a cache with this status may still take from the
// disk with this device, if that is known: nothing if there is no cache, or
// it is on another disk. A status that is old counts as well while the door
// answers, for Pelican may run while its status is not written; the cache
// reports a size of 0 when it stops Pelican.
func unfilled(status string, dev uint64, devKnown bool) int64 {
	found := map[string]string{}
	for _, m := range statusLine.FindAllStringSubmatch(status, -1) {
		found[m[1]] = m[2]
	}
	device, err1 := strconv.ParseUint(found["Device"], 10, 64)
	size, err2 := strconv.ParseInt(found["SizeMb"], 10, 64)
	used, err3 := strconv.ParseInt(found["UsedMb"], 10, 64)
	if errors.Join(err1, err2, err3) != nil || devKnown && device != dev {
		return 0
	}
	return max(0, size-used)
}
