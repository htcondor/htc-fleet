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
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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
	headers      http.Header
}

// pelican is Pelican's side of the socket: it has some objects and can
// download others.
type pelican struct {
	srv     *http.Server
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
	p := &pelican{have: map[string]int64{"/public/here": 5, "/public/cut": 10}, offered: map[string]int64{"/public/small": 5, "/public/large": 300 * mb, "/public/slow": 5}}
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: time.Minute}
	go func() { _ = p.srv.Serve(ln) }()
	t.Cleanup(func() { _ = p.srv.Close() })
	return p
}

func (p *pelican) Seen() []seen {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.seen)
}

func (p *pelican) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := r.Header.Clone()
	h.Del("Connection")
	p.mu.Lock()
	p.seen = append(p.seen, seen{r.Method, r.RequestURI, h})
	size, ok := p.have[r.URL.Path]
	if !ok && r.Header.Get("Cache-Control") == "only-if-cached" {
		p.mu.Unlock()
		w.WriteHeader(http.StatusGatewayTimeout)
		return
	}
	if !ok {
		size, ok = p.offered[r.URL.Path]
	}
	p.mu.Unlock()
	switch {
	case !ok:
		w.WriteHeader(http.StatusNotFound)
	case r.Method != http.MethodGet:
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	case r.URL.Path == "/public/slow":
		w.WriteHeader(http.StatusGatewayTimeout) // as when X-Pelican-Timeout ends first
	case r.URL.Path == "/public/cut":
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "hel")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	default:
		w.Header().Set("Trailer", "X-Transfer-Status")
		_, _ = io.WriteString(w, "hello")
		w.Header().Set("X-Transfer-Status", "200: OK")
	}
}

type doorTest struct {
	t       *testing.T
	path    string
	pelican *pelican
	door    *Door
}

// newDoorTest opens a door, changed first by these.
func newDoorTest(t *testing.T, change ...func(*Door)) *doorTest {
	dir := shortDir(t)
	p := newPelican(t, filepath.Join(dir, "pelican"))
	d, err := Listen(filepath.Join(dir, "door"), filepath.Join(dir, "pelican"))
	if err != nil {
		t.Fatal(err)
	}
	d.room.setSize(1000 * mb)
	for _, c := range change {
		c(d)
	}
	go d.Serve()
	t.Cleanup(func() { _ = d.Close() })
	return &doorTest{t: t, path: filepath.Join(dir, "door"), pelican: p, door: d}
}

// answer is the door's answer to a request.
type answer struct {
	status  int
	body    string
	trailer http.Header
}

// ask is the answer to a request.
func (d *doorTest) ask(method, target string, headers ...string) answer {
	var dialer net.Dialer
	c, err := dialer.DialContext(context.Background(), "unix", d.path)
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	request := strings.Join(append([]string{method + " " + target + " HTTP/1.1", "Host: x"}, append(headers, "", "")...), "\r\n")
	if _, err := io.WriteString(c, request); err != nil {
		d.t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		d.t.Fatal(err)
	}
	return answer{resp.StatusCode, string(body), resp.Trailer}
}

func (d *doorTest) status(method, target string, headers ...string) int {
	return d.ask(method, target, headers...).status
}

func TestTheAnswerIsHandedOnWithItsTrailer(t *testing.T) {
	d := newDoorTest(t)
	for _, target := range []string{"/public/here", "/public/small"} {
		if a := d.ask("GET", target); a.status != 200 || a.body != "hello" || a.trailer.Get("X-Transfer-Status") != "200: OK" {
			t.Errorf("%s: %+v", target, a)
		}
	}
}

func TestAPartIsNotHandedOnAsTheWhole(t *testing.T) {
	d := newDoorTest(t)
	var dialer net.Dialer
	c, err := dialer.DialContext(context.Background(), "unix", d.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = io.WriteString(c, "GET /public/cut HTTP/1.1\r\nHost: x\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, err := io.ReadAll(resp.Body); err == nil {
		t.Errorf("%q, with no error", body)
	}
}

func TestHTTP10IsRefused(t *testing.T) {
	d := newDoorTest(t)
	var dialer net.Dialer
	c, err := dialer.DialContext(context.Background(), "unix", d.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = io.WriteString(c, "GET /public/cut HTTP/1.0\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusHTTPVersionNotSupported || len(d.pelican.Seen()) != 0 {
		t.Errorf("%d; Pelican saw %v", resp.StatusCode, d.pelican.Seen())
	}
}

func TestPelicanGetsThePathOfTheObject(t *testing.T) {
	d := newDoorTest(t)
	d.ask("HEAD", "/public/./x/../a%20b//c%3Fd?e=f")
	if got := d.pelican.Seen(); len(got) != 1 || got[0].path != "/public/a%20b/c%3Fd" {
		t.Errorf("%v", got)
	}
}

func TestWhatIsCachedIsNotLookedForElsewhere(t *testing.T) {
	d := newDoorTest(t)
	d.ask("GET", "/public/here", "Range: bytes=1-")
	want := []seen{{"HEAD", "/public/here", http.Header{"Cache-Control": {"only-if-cached"}}}, {"GET", "/public/here", http.Header{"Range": {"bytes=1-"}}}}
	if got := d.pelican.Seen(); !sameSeen(got, want) {
		t.Errorf("%v", got)
	}
}

func sameSeen(a, b []seen) bool {
	return slices.EqualFunc(a, b, func(x, y seen) bool {
		return x.method == y.method && x.path == y.path && maps.EqualFunc(x.headers, y.headers, slices.Equal)
	})
}

func TestPelicanGetsOnlyTheHeadersThatAreKnown(t *testing.T) {
	d := newDoorTest(t)
	d.ask("HEAD", "/public/here?x=y", "Cookie: a", "X-Forwarded-For: 1.2.3.4", "X-Pelican-JobId: x", "X-Pelican-Timeout: 9.5s",
		"TE: trailers", "X-Transfer-Status: true", "Cache-Control: no-store", "Range: bytes=0-1,5-6")
	want := []seen{{"HEAD", "/public/here", http.Header{"X-Pelican-Timeout": {"9.5s"}, "Te": {"trailers"}, "X-Transfer-Status": {"true"}}}}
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
		{403, "GET", "/PELICAN/ap%C4%B1", nil}, {403, "GET", "http://x/api", nil},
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

// taken is what the door counts as on its way.
func (d *doorTest) taken() int64 {
	d.door.room.mu.Lock()
	defer d.door.room.mu.Unlock()
	return d.door.room.taken
}

// eventually waits until a condition holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 500 {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("not %s", what)
}

func TestRoomForWhatIsOnItsWay(t *testing.T) {
	d := newDoorTest(t)
	var room Room
	room.setSize(1000)
	var fills []*fill
	for _, p := range []string{"/a", "/b"} {
		f, err := room.take(p, 250)
		if err != nil {
			t.Fatal(err)
		}
		fills = append(fills, f)
	}
	var no *refused
	if _, err := room.take("/c", 1); !errors.As(err, &no) || no.status != 503 {
		t.Errorf("one more: %v", err)
	}
	if _, err := room.take("/a", 250); err != nil {
		t.Errorf("the same object again: %v", err)
	}
	room.end(fills[1], whole)
	if _, err := room.take("/c", 1); err != nil {
		t.Error(err)
	}
	if got := d.status("GET", "/public/small"); got != 200 {
		t.Errorf("a small object: %d", got)
	}
	if got := d.taken(); got != 0 {
		t.Errorf("%d bytes are still taken", got)
	}
}

func TestAtMostSoManyObjectsAreCounted(t *testing.T) {
	var room Room
	room.setSize(1 << 40)
	for i := range fills {
		if _, err := room.take(fmt.Sprintf("/%d", i), 1); err != nil {
			t.Fatal(err)
		}
	}
	var no *refused
	if _, err := room.take("/more", 1); !errors.As(err, &no) || no.status != 503 {
		t.Errorf("one more: %v", err)
	}
}

func TestAnObjectIsCountedUntilPelicanHasStoppedFillingIt(t *testing.T) {
	newRoom := func(cached func(string) (bool, error)) *Room {
		r := &Room{every: 5 * time.Millisecond, grace: 100 * time.Millisecond, linger: time.Hour, cached: cached}
		r.setSize(1000)
		return r
	}
	taken := func(r *Room) int64 {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.taken
	}
	never := func(string) (bool, error) { return false, nil }

	r := newRoom(never)
	f, _ := r.take("/a", 200)
	r.end(f, notSent)
	if got := taken(r); got != 0 {
		t.Errorf("a request that Pelican did not get: %d taken", got)
	}

	f, _ = r.take("/a", 200)
	r.end(f, readerGone)
	if got := taken(r); got != 200 {
		t.Errorf("Pelican's reader has just gone: %d taken", got)
	}
	eventually(t, "given back after Pelican has stopped", func() bool { return taken(r) == 0 })

	var have atomic.Bool
	r = newRoom(func(string) (bool, error) { return have.Load(), nil })
	f, _ = r.take("/a", 200)
	g, _ := r.take("/a", 200)
	r.end(f, unknown)
	r.end(g, readerGone)
	time.Sleep(200 * time.Millisecond)
	if got := taken(r); got != 200 {
		t.Errorf("Pelican may still be filling it: %d taken", got)
	}
	have.Store(true)
	eventually(t, "given back once Pelican has it", func() bool { return taken(r) == 0 })

	r = newRoom(func(string) (bool, error) { return false, errors.New("no answer") })
	f, _ = r.take("/a", 200)
	r.end(f, unknown)
	time.Sleep(50 * time.Millisecond)
	if got := taken(r); got != 200 {
		t.Errorf("Pelican does not answer: %d taken", got)
	}
	r.setSize(1000)
	if got := taken(r); got != 0 {
		t.Errorf("Pelican started again: %d taken", got)
	}

	r = newRoom(never)
	f, _ = r.take("/a", 200)
	r.setSize(1000)
	r.end(f, unknown)
	if got := taken(r); got != 0 {
		t.Errorf("for a Pelican that has ended: %d taken", got)
	}
}

func TestA504IsNotTheWhole(t *testing.T) {
	d := newDoorTest(t, func(d *Door) { d.room.every = 10 * time.Millisecond })
	for range 3 {
		if got := d.status("GET", "/public/slow", "X-Pelican-Timeout: 1ms"); got != 504 {
			t.Fatalf("%d", got)
		}
	}
	if got := d.taken(); got != 5 {
		t.Errorf("after 504s: %d taken", got)
	}
	d.pelican.mu.Lock()
	d.pelican.have["/public/slow"] = 5
	d.pelican.mu.Unlock()
	eventually(t, "given back once Pelican has it", func() bool { return d.taken() == 0 })
}

// failing is Pelican's socket, where a GET fails after the connection is
// made, and the request written, or not.
type failing struct {
	http.RoundTripper
	written bool
}

func (f failing) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		return f.RoundTripper.RoundTrip(req)
	}
	if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && f.written {
		trace.GotConn(httptrace.GotConnInfo{})
		trace.WroteRequest(httptrace.WroteRequestInfo{})
	}
	return nil, errors.New("gone")
}

func TestARequestThatPelicanMayNotHaveHadIsNotCounted(t *testing.T) {
	for _, written := range []bool{false, true} {
		d := newDoorTest(t, func(d *Door) { d.client = &http.Client{Transport: failing{d.client.Transport, written}} })
		if got := d.status("GET", "/public/small"); got != 503 {
			t.Errorf("%d", got)
		}
		if got, want := d.taken(), map[bool]int64{false: 0, true: 5}[written]; got != want {
			t.Errorf("written %v: %d taken, want %d", written, got, want)
		}
	}
}

func TestAtMostSoManyConnectionsAtOnce(t *testing.T) {
	var users atomic.Uint32
	d := newDoorTest(t, func(d *Door) { d.ln.peer = func(net.Conn) (uint32, bool) { return users.Add(1), true } })
	dial := func() net.Conn { return dialDoor(t, d.path) }
	closed := func(c net.Conn) bool {
		n, err := c.Read(make([]byte, 1))
		return n == 0 && errors.Is(err, io.EOF)
	}
	var held []net.Conn
	for range connections {
		held = append(held, dial())
	}
	if !closed(dial()) {
		t.Fatal("one too many is not closed")
	}
	_ = held[0].Close()
	for tries := 0; ; tries++ {
		c := dial()
		_, _ = io.WriteString(c, "HEAD /public/here HTTP/1.1\r\nHost: x\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "HEAD"})
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if tries == 100 {
			t.Fatalf("once one is closed: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, c := range held {
		_ = c.Close()
	}

	// One user, or users that are not known.
	for _, known := range []bool{true, false} {
		var user atomic.Uint32
		user.Store(7)
		d := newDoorTest(t, func(d *Door) {
			d.ln.peer = func(net.Conn) (uint32, bool) { u := user.Load(); return u, known || u != 7 }
		})
		for range perClient {
			dialDoor(t, d.path)
		}
		if !closed(dialDoor(t, d.path)) {
			t.Errorf("known %v: one too many of one user is not closed", known)
		}
		user.Store(8)
		c := dialDoor(t, d.path)
		_, _ = io.WriteString(c, "HEAD /public/here HTTP/1.1\r\nHost: x\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "HEAD"})
		if err != nil {
			t.Errorf("known %v: another user: %v", known, err)
			continue
		}
		_ = resp.Body.Close()
	}
}

// dialDoor connects to the door.
func dialDoor(t *testing.T, path string) net.Conn {
	var dialer net.Dialer
	c, err := dialer.DialContext(context.Background(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	return c
}

func TestTheDoorAnswersOptionsItself(t *testing.T) {
	d := newDoorTest(t)
	// The plugin asks so whether the door has a place for it.
	if got := d.status("OPTIONS", "*"); got != 200 || len(d.pelican.Seen()) != 0 {
		t.Errorf("%d; Pelican saw %v", got, d.pelican.Seen())
	}
}

func TestWithoutPelican(t *testing.T) {
	d := newDoorTest(t)
	_ = d.pelican.srv.Close()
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

func TestAnOldStatusCountsWhileTheDoorAnswers(t *testing.T) {
	status := "Time = 1\nSizeMb = 500\nUsedMb = 120\nReady = True\nDevice = 7\n"
	asked := false
	for _, c := range []struct {
		why     string
		fresh   bool
		answers bool
		want    int64
	}{
		{"fresh", true, false, 380},
		{"old, and the door answers", false, true, 380},
		{"old, and no door", false, false, 0},
	} {
		asked = false
		got := reservation(status, c.fresh, func() bool { asked = true; return c.answers }, 7, true)
		if got != c.want || c.fresh && asked {
			t.Errorf("%s: %d (asked the door: %t)", c.why, got, asked)
		}
	}
}

func TestWhatTheCacheMayStillTake(t *testing.T) {
	status := func(time float64, size, used int64, dev uint64) string {
		return fmt.Sprintf("Time = %g\nSizeMb = %d\nUsedMb = %d\nReady = True\nDevice = %d\n", time, size, used, dev)
	}
	for _, c := range []struct {
		why, status string
		devKnown    bool
		want        int64
	}{
		{"no cache", "", true, 0},
		{"running", status(99, 500, 120, 7), true, 380},
		{"its status is old", status(1, 500, 120, 7), true, 380},
		{"Pelican does not run", status(99, 0, 120, 7), true, 0},
		{"another disk", status(99, 500, 120, 8), true, 0},
		{"the disk is not known", status(99, 500, 120, 8), false, 380},
		{"no device", "Time = 99\nSizeMb = 500\nUsedMb = 120\nReady = True\n", true, 0},
	} {
		if got := unfilled(c.status, 7, c.devKnown); got != c.want {
			t.Errorf("%s: %d, want %d", c.why, got, c.want)
		}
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

// cache is a 2048 MB cache.
func (s *supervisorTest) cache(free int64) *Cache {
	c := newCache(2048, 1000)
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
	c := s.cache(free)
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

func TestThatPelicanDoesNotAnswerDoesNotStopTheLooks(t *testing.T) {
	s := newSupervisorTest(t)
	c := s.cache(50000)
	c.probe = 20 * time.Millisecond
	if err := os.MkdirAll(filepath.Dir(c.socket), 0o700); err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", c.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() { // takes connections and says nothing
		var held []net.Conn
		for {
			conn, err := ln.Accept()
			if err != nil {
				for _, h := range held {
					_ = h.Close()
				}
				return
			}
			held = append(held, conn)
		}
	}()
	full := time.Now().Add(300 * time.Millisecond)
	c.freeMB = func(string) (int64, error) {
		if time.Now().After(full) {
			return 0, nil
		}
		return 50000, nil
	}
	c.sleep = func(time.Duration) error { return errEnough }
	done := make(chan error, 1)
	go func() { done <- c.run() }()
	select {
	case err := <-done:
		if !errors.Is(err, errEnough) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the free space was not looked at")
	}
	_ = c.entrance.Close()
	if !strings.Contains(s.out.String(), "MB of disk are free; deleting") {
		t.Errorf("%s", s.out.String())
	}
}

func TestTheStatusSaysPelicanDoesNotRunOnceStopped(t *testing.T) {
	s := newSupervisorTest(t)
	c := s.cache(50000)
	stop := make(chan os.Signal, 1)
	done := make(chan struct{})
	go func() {
		c.supervise(stop)
		close(done)
	}()
	size := func() string {
		b, _ := os.ReadFile(c.status)
		m := regexp.MustCompile(`(?m)^SizeMb = (\d+)$`).FindStringSubmatch(string(b))
		if m == nil {
			return ""
		}
		return m[1]
	}
	eventually(t, "running", func() bool { return size() == "2048" })
	stop <- syscall.SIGTERM
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("it did not stop")
	}
	_ = c.entrance.Close()
	if got := size(); got != "0" {
		t.Errorf("SizeMb = %s once stopped", got)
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
	c := s.cache(50000)
	c.sleep = func(time.Duration) error { return errEnough }
	err := c.run()
	if c.entrance != nil {
		_ = c.entrance.Close()
	}
	if !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("%v", err)
	}
}

func TestPelicansMessagesAreCut(t *testing.T) {
	var out bytes.Buffer
	forward(strings.NewReader("see https://x.test/y?authz=z and eyJabcdefghijklmnopqrstuvwxyz0123\n"+strings.Repeat("x\n", 200)), &out)
	if !strings.Contains(out.String(), "pelican: see https://... and (token)\n") {
		t.Errorf("%q", out.String())
	}
	if n := strings.Count(out.String(), "\n"); n > 2*perMinute {
		t.Errorf("%d lines", n)
	}
}
