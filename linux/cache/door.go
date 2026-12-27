package cache

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// The door is the Unix socket at which jobs' clients reach the cache. It
// passes on to Pelican's own socket, which only this container has, one
// request for one public object at a time.

const (
	connections = 64
	idle        = 60 * time.Second // that a client or Pelican may take over the next bytes
	block       = 1 << 20
	linger      = 3600 // seconds that a download whose client went away is counted at most
)

// refused is a request that the door answers itself.
type refused struct {
	status int
	why    string
}

func (r *refused) Error() string { return r.why }

// Room is how much may be on its way into the cache at once.
type Room struct {
	mu          sync.Mutex
	size, taken int64 // bytes
}

func (r *Room) setSize(size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.size = size
}

func (r *Room) take(length int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if length > r.size/4 {
		return &refused{507, "larger than a quarter of the cache"}
	}
	if r.taken+length > r.size/2 {
		return &refused{503, "too much is being downloaded already"}
	}
	r.taken += length
	return nil
}

func (r *Room) giveBack(length int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.taken -= length
}

// giveBackOnceCached counts a download that Pelican goes on with after its
// client went away until Pelican has the object, or stops answering, or
// the rounds of 5 seconds have passed.
func (r *Room) giveBackOnceCached(length int64, cached func() (bool, error), wait func(time.Duration), rounds int) {
	defer r.giveBack(length)
	for range rounds {
		wait(5 * time.Second)
		if ok, err := cached(); ok || err != nil {
			return
		}
	}
}

// headers are the headers that a client may send, and what they may say.
// Pelican learns of no other.
var headers = []struct {
	name    string
	pattern *regexp.Regexp
}{
	{"Range", regexp.MustCompile(`^bytes=[0-9]{1,18}-[0-9]{0,18}$`)},
	{"X-Pelican-Timeout", regexp.MustCompile(`^[0-9.]{1,12}(?:ms|s|m)(?:[0-9.]{1,12}s)?$`)},
	{"X-Transfer-Status", regexp.MustCompile(`^true$`)},
	{"TE", regexp.MustCompile(`^trailers$`)},
	{"If-None-Match", regexp.MustCompile(`^(?:W/)?"[\x21\x23-\x7e]{1,200}"$`)},
	{"Cache-Control", regexp.MustCompile(`^only-if-cached$`)},
}

var onlyIfCached = []field{{"Cache-Control", "only-if-cached"}}

// idleConn is a connection on which each read and each write must be done
// within idle.
type idleConn struct{ net.Conn }

func (c idleConn) Read(b []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(idle)); err != nil {
		return 0, err
	}
	return c.Conn.Read(b)
}

func (c idleConn) Write(b []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(idle)); err != nil {
		return 0, err
	}
	return c.Conn.Write(b)
}

// send sends a request to Pelican and is the connection on which its answer
// comes.
func send(socket, method, path string, fields []field) (net.Conn, error) {
	dialer := net.Dialer{Timeout: idle}
	c, err := dialer.DialContext(context.Background(), "unix", socket)
	if err != nil {
		return nil, err
	}
	text := method + " " + path + " HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n"
	for _, f := range fields {
		text += f.name + ": " + f.value + "\r\n"
	}
	if _, err := (idleConn{c}).Write([]byte(text + "\r\n")); err != nil {
		_ = c.Close()
		return nil, err
	}
	return idleConn{c}, nil
}

var (
	statusLine = regexp.MustCompile(`^HTTP/1\.1 ([0-9]{3}) `)
	lengthLine = regexp.MustCompile(`(?i)^content-length:[\t\n\v\f\r ]*([0-9]{1,18})[\t\n\v\f\r ]*$`)
)

// ask is the status and the length in Pelican's answer to a request whose
// answer has no body. known says whether the answer had a length.
func ask(socket, path string, fields []field, method string) (status int, length int64, known bool, err error) {
	c, err := send(socket, method, path, fields)
	if err != nil {
		return 0, 0, false, err
	}
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	first, err := readLine(r, 1000)
	if err != nil {
		return 0, 0, false, err
	}
	m := statusLine.FindSubmatch(first)
	if m == nil {
		return 0, 0, false, errors.New("no answer from Pelican")
	}
	status, _ = strconv.Atoi(string(m[1]))
	for {
		line, err := readLine(r, 70000)
		if err != nil {
			return 0, 0, false, err
		}
		if len(line) == 0 {
			break
		}
		if found := lengthLine.FindSubmatch(line); found != nil {
			length, _ = strconv.ParseInt(string(found[1]), 10, 64)
			known = true
		}
		if s := string(line); s == "\r\n" || s == "\n" {
			break
		}
	}
	return status, length, known, nil
}

// Door takes the requests of the clients of the cache.
type Door struct {
	room    Room
	pelican string // Pelican's own socket
	ln      *net.UnixListener
	places  chan struct{}
}

// Listen opens a door at a path, in front of Pelican's socket. Anybody may
// connect to it.
func Listen(path, pelican string) (*Door, error) {
	if err := syscall.Unlink(path); err != nil && !errors.Is(err, syscall.ENOENT) {
		return nil, &os.PathError{Op: "unlink", Path: path, Err: err}
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	ln.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o666); err != nil { //nolint:gosec // every job may connect
		_ = ln.Close()
		return nil, err
	}
	return &Door{pelican: pelican, ln: ln, places: make(chan struct{}, connections)}, nil
}

// Serve takes connections until the door is closed. A connection beyond
// the first 64 is closed at once.
func (d *Door) Serve() {
	for {
		c, err := d.ln.AcceptUnix()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		select {
		case d.places <- struct{}{}:
			go func() {
				defer func() { <-d.places }()
				d.handle(c)
			}()
		default:
			_ = c.CloseWrite()
			_ = c.Close()
		}
	}
}

// Close closes the door.
func (d *Door) Close() error { return d.ln.Close() }

// handle answers the one request that a connection carries.
func (d *Door) handle(c *net.UnixConn) {
	defer func() {
		_ = c.CloseWrite()
		_ = c.Close()
	}()
	conn := idleConn{c}
	req, ok := readRequest(bufio.NewReaderSize(conn, 8192), conn)
	if !ok {
		return
	}
	switch req.command {
	case "GET", "HEAD", "PROPFIND":
		d.serve(conn, req)
	default:
		sendError(conn, req.version, req.command, 501, "Unsupported method ("+repr(req.command)+")", "")
	}
}

// errDropped is a request that is not answered at all.
var errDropped = errors.New("dropped")

func (d *Door) serve(w io.Writer, req *request) {
	var taken int64
	var path string
	whole, used := false, false
	err := func() error {
		if _, ok := req.get("Authorization"); ok {
			return &refused{403, "only public objects are kept here"}
		}
		if _, chunked := req.get("Transfer-Encoding"); req.getOr("Content-Length", "0") != "0" || chunked {
			return &refused{400, "a request has no body"}
		}
		var err error
		if path, err = objectPath(req.path); err != nil {
			return err
		}
		var fields []field
		for _, h := range headers {
			if v := req.getOr(h.name, ""); h.pattern.MatchString(v) {
				fields = append(fields, field{h.name, v})
			}
		}
		if req.command == "PROPFIND" {
			if req.getOr("Depth", "") != "0" {
				return &refused{403, "directories are not listed here"}
			}
			fields = append(fields, field{"Depth", "0"})
		}
		if req.command == "GET" && !has(fields, "Cache-Control") {
			if taken, err = d.admit(path, fields); err != nil {
				return err
			}
		}
		s, err := send(d.pelican, req.command, path, fields)
		if err != nil {
			return err
		}
		defer func() { _ = s.Close() }()
		if err := relay(s, w, &used); err != nil {
			return err
		}
		whole = true
		return nil
	}()
	var no *refused
	switch {
	case err == nil, errors.Is(err, errDropped):
	case errors.As(err, &no):
		refuse(w, req, no.status, no.why)
	case !used:
		refuse(w, req, 503, "the cache is not running")
	}
	if taken != 0 && !whole {
		go d.room.giveBackOnceCached(taken, func() (bool, error) {
			status, _, _, err := ask(d.pelican, path, onlyIfCached, "HEAD")
			return status == 200, err
		}, time.Sleep, linger/5)
	} else {
		d.room.giveBack(taken)
	}
}

func has(fields []field, name string) bool {
	for _, f := range fields {
		if f.name == name {
			return true
		}
	}
	return false
}

// admit is the length of an object that may be downloaded, if the cache
// does not have it, once there is room for it; 0 if the cache has it.
func (d *Door) admit(path string, fields []field) (int64, error) {
	status, _, _, err := ask(d.pelican, path, onlyIfCached, "HEAD")
	if err != nil {
		return 0, err
	}
	if status == 200 {
		return 0, nil
	}
	if has(fields, "Range") {
		return 0, &refused{503, "a part of what is not here"}
	}
	var timeout []field
	for _, f := range fields {
		if f.name == "X-Pelican-Timeout" {
			timeout = append(timeout, f)
		}
	}
	status, length, known, err := ask(d.pelican, path, timeout, "HEAD")
	if err != nil {
		return 0, err
	}
	if status != 200 {
		if status < 400 {
			status = 502
		}
		return 0, &refused{status, "the federation did not offer the object"}
	}
	if !known {
		return 0, &refused{502, "the object's size is not known"}
	}
	if err := d.room.take(length); err != nil {
		return 0, err
	}
	return length, nil
}

// relay hands on Pelican's answer as it is, with its trailer.
func relay(from io.Reader, to io.Writer, used *bool) error {
	buf := make([]byte, block)
	for {
		n, err := from.Read(buf)
		if n > 0 {
			*used = true
			if _, werr := to.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// refuse answers a request with an error, as JSON.
func refuse(w io.Writer, req *request, status int, why string) {
	body := fmt.Sprintf(`{"error": %s}`, jsonString(why))
	a := answer{version: req.version}
	a.status(status, phrase(status))
	a.header("Content-Type", "application/json")
	a.header("Content-Length", strconv.Itoa(len(body)))
	a.header("Connection", "close")
	if a.end(w) != nil {
		return
	}
	if req.command != "HEAD" {
		_, _ = io.WriteString(w, body)
	}
}
