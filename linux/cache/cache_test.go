package cache

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const mb = 1 << 20

// shortDir is a folder whose path is short enough for sockets, which are at
// most some 100 characters long.
func shortDir(t *testing.T) string {
	dir, err := os.MkdirTemp("/tmp", "cache")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type seen struct {
	method, path string
	headers      map[string]string
}

// pelican is Pelican's side of the socket: it has some objects and can
// download others.
type pelican struct {
	ln      net.Listener
	have    map[string]int64
	offered map[string]int64
	mu      sync.Mutex
	seen    []seen
}

func newPelican(t *testing.T, path string) *pelican {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	p := &pelican{ln: ln, have: map[string]int64{"/public/here": 5}, offered: map[string]int64{"/public/small": 5, "/public/large": 300 * mb}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.answer(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return p
}

func (p *pelican) Seen() []seen {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.seen)
}

func (p *pelican) answer(c net.Conn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	first, err := r.ReadString('\n')
	if err != nil {
		return
	}
	words := strings.Fields(first)
	if len(words) != 3 {
		return
	}
	method, path := words[0], words[1]
	headers := map[string]string{}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		name, value, _ := strings.Cut(line, ": ")
		if name != "Host" && name != "Connection" {
			headers[name] = value
		}
	}
	p.mu.Lock()
	p.seen = append(p.seen, seen{method, path, headers})
	size, ok := p.have[path]
	if !ok && headers["Cache-Control"] == "only-if-cached" {
		p.mu.Unlock()
		empty200(c, 504, 0)
		return
	}
	if !ok {
		size, ok = p.offered[path]
	}
	p.mu.Unlock()
	switch {
	case !ok:
		empty200(c, 404, 0)
	case method != "GET":
		empty200(c, 200, size)
	default:
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nTrailer: X-Transfer-Status\r\nTransfer-Encoding: chunked\r\n\r\n"+
			"5\r\nhello\r\n0\r\nX-Transfer-Status: 200: OK\r\n\r\n")
	}
}

func empty200(c net.Conn, status int, size int64) {
	_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Length: %d\r\n\r\n", status, phrase(status), size)
}

type doorTest struct {
	t       *testing.T
	path    string
	pelican *pelican
	door    *Door
}

func newDoorTest(t *testing.T) *doorTest {
	dir := shortDir(t)
	p := newPelican(t, filepath.Join(dir, "pelican"))
	d, err := Listen(filepath.Join(dir, "door"), filepath.Join(dir, "pelican"))
	if err != nil {
		t.Fatal(err)
	}
	d.room.setSize(1000 * mb)
	go d.Serve()
	t.Cleanup(func() { _ = d.Close() })
	return &doorTest{t: t, path: filepath.Join(dir, "door"), pelican: p, door: d}
}

// ask is the whole answer to a request.
func (d *doorTest) ask(method, target string, headers ...string) []byte {
	var dialer net.Dialer
	c, err := dialer.DialContext(context.Background(), "unix", d.path)
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	request := strings.Join(append([]string{method + " " + target + " HTTP/1.1", "Host: x"}, append(headers, "", "")...), "\r\n")
	if _, err := c.Write(latin1Bytes(request)); err != nil {
		d.t.Fatal(err)
	}
	b, err := io.ReadAll(c)
	if err != nil {
		d.t.Fatal(err)
	}
	return b
}

func (d *doorTest) status(method, target string, headers ...string) int {
	f := strings.Fields(string(d.ask(method, target, headers...)))
	if len(f) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(f[1])
	return n
}

func TestTheAnswerIsHandedOnWithItsTrailer(t *testing.T) {
	d := newDoorTest(t)
	for _, target := range []string{"/public/here", "/public/small"} {
		if got := d.ask("GET", target); !bytes.HasSuffix(got, []byte("\r\n\r\n5\r\nhello\r\n0\r\nX-Transfer-Status: 200: OK\r\n\r\n")) {
			t.Errorf("%s: %q", target, got)
		}
	}
}

func TestWhatIsCachedIsNotLookedForElsewhere(t *testing.T) {
	d := newDoorTest(t)
	d.ask("GET", "/public/here", "Range: bytes=1-")
	want := []seen{{"HEAD", "/public/here", map[string]string{"Cache-Control": "only-if-cached"}}, {"GET", "/public/here", map[string]string{"Range": "bytes=1-"}}}
	if got := d.pelican.Seen(); !sameSeen(got, want) {
		t.Errorf("%v", got)
	}
}

func sameSeen(a, b []seen) bool {
	return slices.EqualFunc(a, b, func(x, y seen) bool {
		return x.method == y.method && x.path == y.path && maps.Equal(x.headers, y.headers)
	})
}

func TestPelicanGetsOnlyTheHeadersThatAreKnown(t *testing.T) {
	d := newDoorTest(t)
	d.ask("HEAD", "/public/here?x=y", "Cookie: a", "X-Forwarded-For: 1.2.3.4", "X-Pelican-JobId: x", "X-Pelican-Timeout: 9.5s",
		"TE: trailers", "X-Transfer-Status: true", "Cache-Control: no-store", "Range: bytes=0-1,5-6")
	want := []seen{{"HEAD", "/public/here", map[string]string{"X-Pelican-Timeout": "9.5s", "TE": "trailers", "X-Transfer-Status": "true"}}}
	if got := d.pelican.Seen(); !sameSeen(got, want) {
		t.Errorf("%v", got)
	}
}

func TestWhatIsRefused(t *testing.T) {
	d := newDoorTest(t)
	for _, c := range []struct {
		status         int
		method, target string
		headers        []string
	}{
		{403, "GET", "/public/here", []string{"Authorization: Bearer x"}}, {403, "HEAD", "/public/here", []string{"authorization: x"}},
		{403, "GET", "/public/here?authz=x", nil}, {403, "GET", "/public/here?a=b&authz=", nil},
		{403, "GET", "/pelican/api/v1.0/evict?path=/public/here", nil}, {403, "GET", "//pelican/./api/v1.0/prestage", nil},
		{403, "GET", "/a/..%2fpelican/%61pi/v1.0/prestage", nil}, {403, "GET", "/api/v1.0/health", nil},
		{403, "PROPFIND", "/public", []string{"Depth: 1"}}, {403, "PROPFIND", "/public", nil},
		{400, "GET", "/public/here", []string{"Content-Length: 3"}}, {400, "GET", "/public/a%0d%0ab", nil}, {400, "GET", "/public/%ff", nil},
		{400, "GET", "public", nil},
		{501, "PUT", "/public/here", nil}, {501, "DELETE", "/public/here", nil},
	} {
		if got := d.status(c.method, c.target, c.headers...); got != c.status {
			t.Errorf("%s %s %v: %d, want %d", c.method, c.target, c.headers, got, c.status)
		}
	}
	if got := d.pelican.Seen(); len(got) != 0 {
		t.Errorf("Pelican saw %v", got)
	}
}

func TestWhatIsNotWorthAPlaceIsNotDownloaded(t *testing.T) {
	d := newDoorTest(t)
	for _, c := range []struct {
		status          int
		target, headers string
	}{{507, "/public/large", ""}, {503, "/public/small", "Range: bytes=1-"}, {404, "/public/none", ""}} {
		var headers []string
		if c.headers != "" {
			headers = []string{c.headers}
		}
		if got := d.status("GET", c.target, headers...); got != c.status {
			t.Errorf("%s: %d, want %d", c.target, got, c.status)
		}
	}
	for _, s := range d.pelican.Seen() {
		if s.method == "GET" {
			t.Errorf("Pelican was asked for %s", s.path)
		}
	}
}

func TestRoomForWhatIsOnItsWay(t *testing.T) {
	d := newDoorTest(t)
	var room Room
	room.setSize(1000)
	for _, n := range []int64{250, 250} {
		if err := room.take(n); err != nil {
			t.Fatal(err)
		}
	}
	var no *refused
	if err := room.take(1); !errors.As(err, &no) || no.status != 503 {
		t.Errorf("one more: %v", err)
	}
	room.giveBack(250)
	if err := room.take(1); err != nil {
		t.Error(err)
	}
	if got := d.status("GET", "/public/small"); got != 200 {
		t.Errorf("a small object: %d", got)
	}
	d.door.room.mu.Lock()
	defer d.door.room.mu.Unlock()
	if d.door.room.taken != 0 {
		t.Errorf("%d bytes are still taken", d.door.room.taken)
	}
}

func TestADownloadWhoseClientWentAwayCountsUntilItIsCached(t *testing.T) {
	room := Room{size: 1000, taken: 200}
	answers := []bool{false, false, true}
	var waited []time.Duration
	room.giveBackOnceCached(200, func() (bool, error) {
		ok := answers[0]
		answers = answers[1:]
		return ok, nil
	}, func(d time.Duration) { waited = append(waited, d) }, linger/5)
	if room.taken != 0 || len(waited) != 3 {
		t.Errorf("%d taken after %d waits", room.taken, len(waited))
	}
	room.taken = 200
	room.giveBackOnceCached(200, func() (bool, error) { return false, errors.New("gone") }, func(time.Duration) {}, linger/5)
	if room.taken != 0 {
		t.Errorf("Pelican gone: %d taken", room.taken)
	}
	room.taken = 200
	room.giveBackOnceCached(200, func() (bool, error) { return false, nil }, func(time.Duration) {}, 20/5)
	if room.taken != 0 {
		t.Errorf("after the time to linger: %d taken", room.taken)
	}
}

func TestWithoutPelican(t *testing.T) {
	d := newDoorTest(t)
	_ = d.pelican.ln.Close()
	if got := d.status("GET", "/public/here"); got != 503 {
		t.Errorf("%d", got)
	}
}

func TestTheReservationAsConfiguration(t *testing.T) {
	var b bytes.Buffer
	reserve(&b)
	if b.String() != "PelicanCacheUnfilled = 0\n" {
		t.Errorf("%q", b.String())
	}
}

func TestTheSettings(t *testing.T) {
	if size, reserved, ok := settings("SIZE=5\nRESERVED_DISK=7\n"); !ok || size != 5 || reserved != 7 {
		t.Errorf("%d %d %v", size, reserved, ok)
	}
	for _, text := range []string{"", "SIZE=5\n", "SIZE=\nRESERVED_DISK=7\n"} {
		if _, _, ok := settings(text); ok {
			t.Errorf("settings in %q", text)
		}
	}
}

// fakePelican writes that it was started, and a line with a token and a
// query in it, then does as it is told.
const fakePelican = `#!/bin/sh
echo started >> "$FAKE_STARTS"
echo 'a token: eyJabcdefghijklmnopqrstuvwxyz0123 for https://x.test/y?authz=z'
exec $FAKE_DOES
`

// output is what a cache writes, which its goroutines write to as well.
type output struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

type supervisorTest struct {
	t       *testing.T
	tmp     string
	data    string
	out     *output
	used    func(string) int64
	guarded bool
}

var errEnough = errors.New("enough")

func newSupervisorTest(t *testing.T) *supervisorTest {
	tmp := shortDir(t)
	s := &supervisorTest{t: t, tmp: tmp, data: filepath.Join(tmp, "data"), out: &output{}, used: usedMB, guarded: true}
	if err := os.Mkdir(s.data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "pelican-server"), []byte(fakePelican), 0o755); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	t.Setenv("PATH", tmp+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_STARTS", filepath.Join(tmp, "starts"))
	t.Setenv("FAKE_DOES", "sleep 60")
	t.Setenv("HTC_EP_FEDERATION", "") // restored when the test ends
	_ = os.Unsetenv("HTC_EP_FEDERATION")
	return s
}

func (s *supervisorTest) cache(size int64, free int64) *Cache {
	c := newCache(size, 1000)
	c.data, c.socket = s.data, filepath.Join(s.data, "run", "pelican.sock")
	c.status, c.door = filepath.Join(s.tmp, "status"), filepath.Join(s.tmp, "door")
	c.out = s.out
	c.check, c.measure = 10*time.Millisecond, 0
	c.freeMB = func(string) (int64, error) { return free, nil }
	c.usedMB = s.used
	c.guarded = func() bool { return s.guarded }
	c.uptime = func() float64 { return 1 }
	s.t.Cleanup(c.stop)
	return c
}

// runUntil runs a 2048 MB cache until it has paused so many times: how long
// each pause was to be, in seconds.
func (s *supervisorTest) runUntil(pauses int, free int64) []float64 {
	var seen []float64
	c := s.cache(2048, free)
	c.sleep = func(d time.Duration) error {
		seen = append(seen, d.Seconds())
		if len(seen) == pauses {
			return errEnough
		}
		return nil
	}
	if err := c.run(); !errors.Is(err, errEnough) {
		s.t.Fatalf("the supervisor ended: %v", err)
	}
	if c.entrance != nil {
		_ = c.entrance.Close()
	}
	return seen
}

func (s *supervisorTest) starts() int {
	b, _ := os.ReadFile(filepath.Join(s.tmp, "starts"))
	return len(strings.Fields(string(b)))
}

func (s *supervisorTest) left() []string {
	entries, err := os.ReadDir(s.data)
	if err != nil {
		s.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestPelicanIsStartedAgainEachTimeItEnds(t *testing.T) {
	s := newSupervisorTest(t)
	t.Setenv("FAKE_DOES", "false")
	if got := s.runUntil(7, 50000); !slices.Equal(got, []float64{10, 20, 40, 80, 160, 300, 300}) {
		t.Errorf("pauses %v", got)
	}
	if n := s.starts(); n != 7 {
		t.Errorf("%d starts", n)
	}
	if !strings.Contains(s.out.String(), "Pelican ended with code 1; starting again in 10 s") {
		t.Errorf("%s", s.out.String())
	}
}

func TestTheConfiguration(t *testing.T) {
	s := newSupervisorTest(t)
	t.Setenv("FAKE_DOES", "false")
	s.runUntil(1, 50000)
	b, err := os.ReadFile(filepath.Join(s.data, "etc", "pelican.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var found struct {
		LocalCache struct{ Size string }
		Federation struct {
			DiscoveryURL string `json:"DiscoveryUrl"`
		}
		Server struct{ WebHost string }
	}
	if err := json.Unmarshal(b, &found); err != nil {
		t.Fatal(err)
	}
	if found.LocalCache.Size != "2048MB" || found.Federation.DiscoveryURL != "https://osg-htc.org" || found.Server.WebHost != "127.0.0.1" {
		t.Errorf("%+v", found)
	}
}

func TestMoreThanItsSizeIsDeleted(t *testing.T) {
	s := newSupervisorTest(t)
	used := []int64{0, 0, 3000, 0, 0}
	var mu sync.Mutex
	s.used = func(string) int64 {
		mu.Lock()
		defer mu.Unlock()
		if len(used) == 0 {
			return 0
		}
		u := used[0]
		used = used[1:]
		return u
	}
	s.runUntil(1, 50000)
	if left := s.left(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	if !strings.Contains(s.out.String(), "more than its 2048 MB; deleting") {
		t.Errorf("%s", s.out.String())
	}
}

func TestItGivesWayWhenTheDiskFillsUp(t *testing.T) {
	s := newSupervisorTest(t)
	if err := os.MkdirAll(filepath.Join(s.data, "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.data, "objects", "x"), bytes.Repeat([]byte("x"), 2*mb), 0o600); err != nil {
		t.Fatal(err)
	}
	s.runUntil(3, 2000)
	if left := s.left(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	if n := s.starts(); n != 0 {
		t.Errorf("%d starts", n)
	}
	if n := len(regexp.MustCompile("not started: there is room for").FindAllString(s.out.String(), -1)); n != 1 {
		t.Errorf("said %d times: %s", n, s.out.String())
	}
}

func TestNotBeforeTheFirewall(t *testing.T) {
	s := newSupervisorTest(t)
	s.guarded = false
	s.runUntil(3, 50000)
	if n := s.starts(); n != 0 {
		t.Errorf("%d starts", n)
	}
}

func TestWithoutTheProgram(t *testing.T) {
	s := newSupervisorTest(t)
	if err := os.Remove(filepath.Join(s.tmp, "pelican-server")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", s.tmp)
	c := s.cache(2048, 50000)
	c.sleep = func(time.Duration) error { return errEnough }
	err := c.run()
	if c.entrance != nil {
		_ = c.entrance.Close()
	}
	if got := pyError(err); got != "[Errno 2] No such file or directory: 'pelican-server'" {
		t.Errorf("%v: %s", err, got)
	}
}

func TestPelicansMessagesAreCut(t *testing.T) {
	var out bytes.Buffer
	forward(strings.NewReader("see https://x.test/y?authz=z and eyJabcdefghijklmnopqrstuvwxyz0123\n"+strings.Repeat("x\n", 200)), &out)
	if !strings.Contains(out.String(), "pelican: see https://x.test/y?... and (token)\n") {
		t.Errorf("%q", out.String())
	}
	if n := strings.Count(out.String(), "\n"); n > 2*perMinute {
		t.Errorf("%d lines", n)
	}
}
