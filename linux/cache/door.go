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
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The door is the Unix socket at which jobs' clients reach the cache. It
// passes on to Pelican's own socket, which only this container has, one
// request for one public object at a time.

const (
	connections = 64
	perClient   = 16               // connections of one user at once
	idle        = 60 * time.Second // that a client or Pelican may take over the next bytes
	header      = 10 * time.Second // that a client may take over its request
	block       = 1 << 20
	fills       = 256 // objects that Pelican may be filling at once
	// Pelican stops filling an object 10 s after its last reader has gone
	// (LocalCache.PrefetchTimeout; 20 s if that is not set), and looks every
	// 2 s at most.
	grace  = 30 * time.Second
	linger = time.Hour       // that a download Pelican may still be preparing is counted at most
	every  = 5 * time.Second // between looks at whether Pelican has an object
	probe  = 5 * time.Second // that Pelican may take over a look
)

// refused is a request that the door answers itself.
type refused struct {
	status int
	why    string
}

func (r *refused) Error() string { return r.why }

// Room is how much may be on its way into the cache at once: the lengths of
// the objects that Pelican may be filling, each counted once.
type Room struct {
	mu          sync.Mutex
	size, taken int64 // bytes
	filling     map[string]*fill
	run         int // the Pelican that runs, counted from 0
	polling     bool
	// between looks at what Pelican has, and how long an object without a
	// reader is counted after Pelican answered, or may have been asked.
	every, grace, linger time.Duration
	// cached is whether Pelican has all of an object.
	cached func(p string) (bool, error)
}

// fill is an object that Pelican may be filling.
type fill struct {
	path    string
	length  int64
	run     int
	readers int       // requests for it through the door now
	until   time.Time // when Pelican has stopped filling it, at the latest, once it has no reader
}

// ending is how a request for an object that Pelican did not have ended.
type ending int

const (
	notSent    ending = iota // Pelican did not get the request
	whole                    // Pelican sent all of the object: it has it
	readerGone               // Pelican answered, and stops filling once its reader has gone
	unknown                  // Pelican may still be preparing to fill it
)

// setSize sets the size of the cache that Pelican, newly started, has. A
// Pelican that starts fills nothing.
func (r *Room) setSize(size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.size = size
	r.run++
	for _, f := range r.filling {
		if f.readers == 0 {
			r.remove(f)
		}
	}
}

// take counts an object that a request asks Pelican for. Requests for an
// object that Pelican may be filling already count it once.
func (r *Room) take(p string, length int64) (*fill, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.filling[p]; ok {
		if f.run == r.run {
			f.readers++
			return f, nil
		}
		r.remove(f)
	}
	if length > r.size/4 {
		return nil, &refused{http.StatusInsufficientStorage, "larger than a quarter of the cache"}
	}
	if r.taken+length > r.size/2 || len(r.filling) >= fills {
		return nil, &refused{http.StatusServiceUnavailable, "too much is being downloaded already"}
	}
	if r.filling == nil {
		r.filling = map[string]*fill{}
	}
	f := &fill{path: p, length: length, run: r.run, readers: 1}
	r.filling[p] = f
	r.taken += length
	return f, nil
}

// remove stops counting an object. The caller holds mu.
func (r *Room) remove(f *fill) {
	if r.filling[f.path] == f {
		delete(r.filling, f.path)
		r.taken -= f.length
	}
}

// end ends a request's part in a fill.
func (r *Room) end(f *fill, how ending) {
	if f == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f.readers--
	if how == whole || f.run != r.run {
		r.remove(f)
		return
	}
	until := time.Now()
	switch how {
	case readerGone:
		until = until.Add(r.grace)
	case unknown:
		until = until.Add(r.linger)
	}
	if until.After(f.until) {
		f.until = until
	}
	if f.readers > 0 {
		return
	}
	if !time.Now().Before(f.until) {
		r.remove(f)
		return
	}
	if !r.polling && r.cached != nil {
		r.polling = true
		go r.poll()
	}
}

// poll stops counting each object without a reader once Pelican has it or
// has stopped filling it. It ends when there is none.
func (r *Room) poll() {
	for {
		time.Sleep(r.every)
		r.mu.Lock()
		now := time.Now()
		var waiting []*fill
		for _, f := range r.filling {
			switch {
			case f.readers > 0:
			case !now.Before(f.until):
				r.remove(f)
			default:
				waiting = append(waiting, f)
			}
		}
		if len(waiting) == 0 {
			r.polling = false
			r.mu.Unlock()
			return
		}
		cached := r.cached
		r.mu.Unlock()
		for _, f := range waiting {
			ok, err := cached(f.path)
			if err != nil {
				break // Pelican does not answer now; the time limits still hold
			}
			if ok {
				r.mu.Lock()
				r.remove(f)
				r.mu.Unlock()
			}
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

var onlyIfCached = http.Header{"Cache-Control": {"only-if-cached"}}

// api are the paths of Pelican's own interface, in any case.
var api = regexp.MustCompile(`(?i)^/(?:pelican/)?api(?:/|$)`)

// dottedI are the dotted and the dotless i, which count as an i.
var dottedI = strings.NewReplacer("İ", "i", "ı", "i")

// objectPath is the path of the object that a request is for.
func objectPath(u *url.URL) (string, error) {
	for _, part := range strings.Split(u.RawQuery, "&") {
		name, _, _ := strings.Cut(part, "=")
		if unescaped, err := url.QueryUnescape(name); err == nil {
			name = unescaped
		}
		if name == "authz" {
			return "", &refused{http.StatusForbidden, "only public objects are kept here"}
		}
	}
	p := u.Path
	if !strings.HasPrefix(p, "/") || !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return r < 32 || r == 127 }) {
		return "", &refused{http.StatusBadRequest, "not the path of an object"}
	}
	p = path.Clean(p)
	if api.MatchString(dottedI.Replace(p)) {
		return "", &refused{http.StatusForbidden, "this is not for jobs"}
	}
	return p, nil
}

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

// pelicanClient is a client of Pelican's socket that makes a connection for
// each request and follows no redirection.
func pelicanClient(socket string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				dialer := net.Dialer{Timeout: idle}
				c, err := dialer.DialContext(ctx, "unix", socket)
				if err != nil {
					return nil, err
				}
				return idleConn{c}, nil
			},
			DisableKeepAlives:  true,
			DisableCompression: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// pelicanRequest is a request to Pelican with only these headers.
func pelicanRequest(ctx context.Context, method, p string, h http.Header) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost", nil)
	if err != nil {
		return nil, err
	}
	req.URL.Path = p
	if h != nil {
		req.Header = h.Clone()
	}
	req.Header["User-Agent"] = []string{""} // none
	return req, nil
}

// ask is the status of Pelican's answer to a request that has no body, and
// the length that the answer gives, -1 if none.
func ask(ctx context.Context, client *http.Client, method, p string, h http.Header) (status int, length int64, err error) {
	req, err := pelicanRequest(ctx, method, p, h)
	if err != nil {
		return 0, 0, err
	}
	resp, err := client.Do(req) //nolint:gosec // Pelican's own socket
	if err != nil {
		return 0, 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.ContentLength, nil
}

// limitListener closes at once each connection beyond so many, and beyond so
// many of one user.
type limitListener struct {
	net.Listener
	all, each int
	// peer is the user at the other end of a connection, and whether it is
	// known. Connections whose user is not known count as one user's.
	peer func(net.Conn) (uint32, bool)

	mu     sync.Mutex
	open   int
	byUser map[uint32]int
}

// unknownUser stands for the users that are not known.
const unknownUser = ^uint32(0)

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil, err
		}
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		user, ok := l.peer(c)
		if !ok {
			user = unknownUser
		}
		l.mu.Lock()
		if l.open < l.all && l.byUser[user] < l.each {
			l.open++
			l.byUser[user]++
			l.mu.Unlock()
			return &placeConn{Conn: c, l: l, user: user}, nil
		}
		l.mu.Unlock()
		_ = c.Close()
	}
}

func (l *limitListener) leave(user uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.open--
	if l.byUser[user]--; l.byUser[user] == 0 {
		delete(l.byUser, user)
	}
}

// placeConn gives back its place when it is closed.
type placeConn struct {
	net.Conn
	l    *limitListener
	user uint32
	once sync.Once
}

func (c *placeConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { c.l.leave(c.user) })
	return err
}

// Door takes the requests of the clients of the cache.
type Door struct {
	room   Room
	client *http.Client // of Pelican's own socket
	ln     *limitListener
	srv    *http.Server
}

// Listen opens a door at a path, in front of Pelican's socket. Anybody may
// connect to it.
func Listen(socket, pelican string) (*Door, error) {
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	ln.SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0o666); err != nil { //nolint:gosec // every job may connect
		_ = ln.Close()
		return nil, err
	}
	d := &Door{
		client: pelicanClient(pelican),
		ln:     &limitListener{Listener: ln, all: connections, each: perClient, peer: peerUser, byUser: map[uint32]int{}},
	}
	d.room.every, d.room.grace, d.room.linger = every, grace, linger
	d.room.cached = func(p string) (bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), probe)
		defer cancel()
		status, _, err := ask(ctx, d.client, http.MethodHead, p, onlyIfCached)
		return status == http.StatusOK, err
	}
	d.srv = &http.Server{
		Handler:           d,
		ReadHeaderTimeout: header,
		MaxHeaderBytes:    1 << 16,
	}
	d.srv.SetKeepAlivesEnabled(false)
	return d, nil
}

// Serve takes connections until the door is closed.
func (d *Door) Serve() { _ = d.srv.Serve(d.ln) }

// Close closes the door and the connections through it.
func (d *Door) Close() error { return d.srv.Close() }

// ServeHTTP answers a client's GET, HEAD or PROPFIND of a public object.
func (d *Door) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var f *fill // the object, if Pelican does not have it
	how := notSent
	defer func() { d.room.end(f, how) }()
	err := func() error {
		if !r.ProtoAtLeast(1, 1) {
			// A cut-off answer must not read as whole: HTTP/1.0 ends an answer by
			// closing the connection, as the door does when it cannot finish one.
			return &refused{http.StatusHTTPVersionNotSupported, "HTTP/1.1 is needed"}
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead, "PROPFIND":
		default:
			return &refused{http.StatusNotImplemented, "unsupported method"}
		}
		if _, ok := r.Header["Authorization"]; ok {
			return &refused{http.StatusForbidden, "only public objects are kept here"}
		}
		if r.ContentLength != 0 {
			return &refused{http.StatusBadRequest, "a request has no body"}
		}
		p, err := objectPath(r.URL)
		if err != nil {
			return err
		}
		h := http.Header{}
		for _, allowed := range headers {
			if v := r.Header.Get(allowed.name); allowed.pattern.MatchString(v) {
				h.Set(allowed.name, v)
			}
		}
		if r.Method == "PROPFIND" {
			if r.Header.Get("Depth") != "0" {
				return &refused{http.StatusForbidden, "directories are not listed here"}
			}
			h.Set("Depth", "0")
		}
		if r.Method == http.MethodGet && h.Get("Cache-Control") == "" {
			if f, err = d.admit(r.Context(), p, h); err != nil {
				return err
			}
		}
		// Whether Pelican may have had the request.
		var mu sync.Mutex
		connected, unwritten := false, false
		ctx := httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { mu.Lock(); connected = true; mu.Unlock() },
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				mu.Lock()
				unwritten = info.Err != nil
				mu.Unlock()
			},
		})
		req, err := pelicanRequest(ctx, r.Method, p, h)
		if err != nil {
			return err
		}
		resp, err := d.client.Do(req) //nolint:gosec // Pelican's own socket
		if err != nil {
			mu.Lock()
			if connected && !unwritten {
				how = unknown
			}
			mu.Unlock()
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		how = readerGone
		if resp.StatusCode == http.StatusGatewayTimeout {
			// Pelican answers so when the client's X-Pelican-Timeout ends before
			// its download begins, which goes on.
			how = unknown
		}
		if !relay(w, resp) {
			panic(http.ErrAbortHandler) // so that the client cannot take a part for the whole
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			how = whole
		}
		return nil
	}()
	var no *refused
	if errors.As(err, &no) {
		refuse(w, no.status, no.why)
	} else if err != nil {
		refuse(w, http.StatusServiceUnavailable, "the cache is not running")
	}
}

// admit counts an object that may be downloaded, if the cache does not have
// it, once there is room for it; nil if the cache has it.
func (d *Door) admit(ctx context.Context, p string, h http.Header) (*fill, error) {
	status, _, err := ask(ctx, d.client, http.MethodHead, p, onlyIfCached)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK {
		return nil, nil
	}
	if h.Get("Range") != "" {
		return nil, &refused{http.StatusServiceUnavailable, "a part of what is not here"}
	}
	timeout := http.Header{}
	if v := h.Get("X-Pelican-Timeout"); v != "" {
		timeout.Set("X-Pelican-Timeout", v)
	}
	status, length, err := ask(ctx, d.client, http.MethodHead, p, timeout)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		if status < 400 {
			status = http.StatusBadGateway
		}
		return nil, &refused{status, "the federation did not offer the object"}
	}
	if length < 0 {
		return nil, &refused{http.StatusBadGateway, "the object's size is not known"}
	}
	return d.room.take(p, length)
}

// hopByHop are the headers of one connection, which are not handed on.
var hopByHop = []string{"Connection", "Keep-Alive", "Proxy-Connection", "Upgrade", "Transfer-Encoding", "Trailer"}

// relay hands on Pelican's answer, with its trailer, and is whether all of
// it was.
func relay(w http.ResponseWriter, resp *http.Response) bool {
	out := w.Header()
	for k, v := range resp.Header {
		out[k] = v
	}
	for _, k := range hopByHop {
		out.Del(k)
	}
	if _, ok := resp.Header["Content-Type"]; !ok {
		out["Content-Type"] = nil // none, as Pelican had it
	}
	for k := range resp.Trailer {
		out.Add("Trailer", k)
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(idle))
	w.WriteHeader(resp.StatusCode)
	buf := make([]byte, block)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if rc.SetWriteDeadline(time.Now().Add(idle)) != nil {
				return false
			}
			if _, werr := w.Write(buf[:n]); werr != nil || rc.Flush() != nil {
				return false
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false
		}
	}
	for k, v := range resp.Trailer {
		out[http.TrailerPrefix+k] = v
	}
	return true
}

// refuse answers a request with an error, as JSON.
func refuse(w http.ResponseWriter, status int, why string) {
	body, _ := json.Marshal(map[string]string{"error": why})
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Connection", "close")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
