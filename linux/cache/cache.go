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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/big"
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
		check:  check, measure: measure,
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

var setting = regexp.MustCompile(`(?m)^([A-Z_]+)=(.*)$`)

// settings are the size of the cache and what is reserved for the owner, in
// MB, and whether the configuration has both.
func settings(text string) (size, reserved int64, ok bool) {
	found := map[string]string{}
	for _, m := range setting.FindAllStringSubmatch(text, -1) {
		found[m[1]] = m[2]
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
	n, ok := integer(s)
	if !ok {
		return 0, false
	}
	const most = 1 << 60
	switch {
	case n.Cmp(big.NewInt(most)) > 0:
		return most, true
	case n.Cmp(big.NewInt(-most)) < 0:
		return -most, true
	}
	return n.Int64(), true
}

// configuration is Pelican's own configuration. JSON is YAML as well.
func configuration(dir string, sizeMB int64) string {
	at := func(names ...string) string { return filepath.Join(append([]string{dir}, names...)...) }
	socket := at("run", "pelican.sock")
	return jsonIndented(object{
		{"Federation", object{{"DiscoveryUrl", "https://" + htcep.Federation()}}},
		{"Logging", object{{"Level", "warning"}}},
		{"RuntimeDir", at("run")},
		{"LocalCache", object{{"RunLocation", at("run", "cache")}, {"DataLocation", at("objects")}, {"Socket", socket},
			{"Size", fmt.Sprintf("%dMB", sizeMB)}}},
		// Use the federation's caches as any client does, not its origins.
		{"Cache", object{{"EnableSiteLocalMode", true}}},
		// It wants a web server, which nothing uses.
		{"Server", object{{"WebHost", "127.0.0.1"}, {"WebPort", 8444}, {"Hostname", "localhost"},
			{"ExternalWebUrl", "https://localhost:8444"}, {"EnableUI", false}, {"DbLocation", at("etc", "server.sqlite")}}},
		{"Monitoring", object{{"DataLocation", at("run", "monitoring")}, {"EnablePrometheus", false}}},
		{"Shoveler", object{{"Enable", false}}},
	}, "")
}

// object is a JSON object whose members keep their order.
type object []struct {
	key   string
	value any
}

// jsonIndented is a value in JSON with one space of indentation for each
// level.
func jsonIndented(v any, indent string) string {
	switch v := v.(type) {
	case object:
		inner := indent + " "
		parts := make([]string, len(v))
		for i, m := range v {
			parts[i] = inner + jsonString(m.key) + ": " + jsonIndented(m.value, inner)
		}
		return "{\n" + strings.Join(parts, ",\n") + "\n" + indent + "}"
	case string:
		return jsonString(v)
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	}
	panic(fmt.Sprintf("no JSON for %T", v))
}

// start starts Pelican with room for so many MB.
func (c *Cache) start(room int64) error {
	for _, name := range []string{"home", "etc", "run", "objects"} {
		if err := os.MkdirAll(filepath.Join(c.data, name), 0o700); err != nil {
			return err
		}
	}
	path := filepath.Join(c.data, "etc", "pelican.yaml")
	if err := os.WriteFile(path, []byte(configuration(c.data, room)), 0o666); err != nil { //nolint:gosec // the umask decides, as with Python's open
		return err
	}
	cmd := exec.CommandContext(context.Background(), "pelican-server", "serve", "--module", "localcache", "--config", path) //nolint:gosec // our own configuration file
	cmd.Env = withEnv(os.Environ(), "HOME="+filepath.Join(c.data, "home"), "XDG_RUNTIME_DIR="+filepath.Join(c.data, "run"), "GOMEMLIMIT=1GiB")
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

// withEnv is an environment with each name once, the first time it is
// there, and these settings in place of what it had.
func withEnv(environ []string, set ...string) []string {
	var out []string
	at := map[string]int{}
	for _, e := range environ {
		name, _, ok := strings.Cut(e, "=")
		if _, seen := at[name]; !ok || seen {
			continue
		}
		at[name] = len(out)
		out = append(out, e)
	}
	for _, e := range set {
		name, _, _ := strings.Cut(e, "=")
		if i, ok := at[name]; ok {
			out[i] = e
		} else {
			out = append(out, e)
		}
	}
	return out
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
		if _, _, _, err := ask(c.socket, "/", nil, "OPTIONS"); err == nil {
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
	text := fmt.Sprintf("Time = %s\nSizeMb = %d\nUsedMb = %d\nReady = %s\nDevice = %d\n", float(c.uptime()), size, used, r, dev)
	if err := os.WriteFile(c.status+".new", []byte(text), 0o666); err != nil { //nolint:gosec // other components read the status
		return err
	}
	return os.Rename(c.status+".new", c.status)
}

// float is a number as Python writes a float: with ".0" if it is whole.
func float(v float64) string {
	if a := math.Abs(v); a != 0 && (a < 1e-4 || a >= 1e16) {
		return strconv.FormatFloat(v, 'e', -1, 64)
	}
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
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
		} else if err := syscall.Unlink(path); err != nil {
			return &os.PathError{Op: "unlink", Path: path, Err: err}
		}
	}
	return nil
}

// clearOld deletes what an earlier cache left.
func clearOld(door, status, folder string) error {
	for _, path := range []string{door, status} {
		if err := syscall.Unlink(path); err != nil && !errors.Is(err, syscall.ENOENT) {
			return &os.PathError{Op: "unlink", Path: path, Err: err}
		}
	}
	return empty(folder)
}

// usedMB is what the files in a folder take up on the disk.
func usedMB(folder string) int64 {
	var total int64
	_ = filepath.WalkDir(folder, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if fi, err := os.Stat(path); err == nil && fi.IsDir() {
				return nil
			}
		}
		total += blocks(path) * 512 // 0 if evicted meanwhile
		return nil
	})
	return total >> 20
}

// pyError is an error as a Python program would have written it.
func pyError(err error) string {
	var execErr *exec.Error
	if errors.As(err, &execErr) && errors.Is(execErr.Err, exec.ErrNotFound) {
		return fmt.Sprintf("[Errno %d] %s: %s", syscall.ENOENT, strerror(syscall.ENOENT), repr(execErr.Name))
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return err.Error()
	}
	text := fmt.Sprintf("[Errno %d] %s", int(errno), strerror(errno))
	var pathErr *os.PathError
	var linkErr *os.LinkError
	switch {
	case errors.As(err, &pathErr):
		text += ": " + repr(pathErr.Path)
	case errors.As(err, &linkErr):
		text += ": " + repr(linkErr.Old) + " -> " + repr(linkErr.New)
	}
	return text
}

func strerror(errno syscall.Errno) string {
	s := errno.Error()
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// Main runs the cache, if this machine has one, until SIGTERM or SIGINT.
func Main([]string) int {
	text, _ := htcep.Read(conf)
	size, reserved, found := settings(text)
	_, lookErr := exec.LookPath("pelican-server")
	signals := make(chan os.Signal, 1)
	if !found || size <= 0 || lookErr != nil {
		if err := clearOld(htcep.CacheSocket, statusPath(), data); err != nil {
			fmt.Fprintf(os.Stderr, "cache: %s\n", pyError(err))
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
	go func() {
		for {
			err := c.run()
			if errors.Is(err, errStopped) {
				return
			}
			// Such as a full disk.
			c.stop()
			c.say(fmt.Sprintf("%s; starting again in %d s", pyError(err), lastPause))
			if c.sleep(lastPause*time.Second) != nil {
				return
			}
		}
	}()
	<-signals
	c.shutdown()
	return 0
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
	_, _ = fmt.Fprintf(w, "PelicanCacheUnfilled = %d\n", htcep.CacheUnfilled())
}
