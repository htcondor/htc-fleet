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

// Package vpncheck sees every few seconds whether Docker's driver for the
// jobs' VPN answers and the broker it needs is running here. While they do
// not, no job starts and a running one leaves. While the broker is not
// registered with the one at the other end, no job starts.
//
// With USE_OUTBOUND_CCB it also sees whether the daemons have an address
// that the pool's CCB gave this machine: whether the shared port that runs
// now has written one with a CCB ID where the daemons take their address
// from. Until it has, the shared port is told to write it again. HTCondor's
// CCB and the broker keep a machine's CCB ID when they start again, so the ID
// seldom changes while the machine runs, and when it does the shared port
// writes the new address within 5 minutes.
//
// Whether the broker is registered, the broker says when asked on the socket
// where it answers `htc-ccb top`: it is if every upstream it has is
// connected. A broker too old to say is judged by its log instead, by what
// the broker that runs now wrote in it.
package vpncheck

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/logs"
)

const (
	pluginSocket = "/run/docker/plugins/htc-ccb-vpn.sock"
	brokerSocket = "/run/htc-ccb/vpn.sock"
)

// topSocket is where the broker answers `htc-ccb top`: in its LOG directory,
// as CCB_TOP_SOCKET is not set. Only its user and root may connect.
var topSocket = filepath.Join(htcep.Logs, "htc-ccb.top")

var (
	report = filepath.Join(htcep.Local, "vpn")
	// sharedPortAd is where the other daemons take their address from. The
	// shared port writes it every few minutes and when told to reconfigure,
	// not when the CCB gives the machine a new address.
	sharedPortAd = "/var/lock/condor/shared_port_ad"
	// procs are the processes' names.
	procs = "/proc/[0-9]*/comm"
)

var (
	state = regexp.MustCompile(`msg="(?:(\*\* CCB starting|upstream registration dropped)|inside CCB registered upstream` +
		`|upstream registration resumed|upstream assigned this CCB a new tunnel contact)`)
	myAddress = regexp.MustCompile(`(?m)^MyAddress = "<(.*)>"$`)
	// brokerTime is the time of a line of the broker's.
	brokerTime = regexp.MustCompile(`(?:^|\s)time=(\S+)`)
)

// The processes that write the broker's log and the shared port's address,
// as /proc names them
const (
	brokerName     = "htc-ccb"
	sharedPortName = "condor_shared_p"
)

// slack is how much sooner than a process started what it wrote may seem to
// have been written: the times are to the second.
const slack = 2 * time.Second

// started is when the newest process of a name started, and whether one
// runs.
var started = func(name string) (time.Time, bool) { return startedIn("/proc", name) }

// startedIn is started, with the processes' files below proc.
func startedIn(proc, name string) (time.Time, bool) {
	stat, _ := htcep.Read(proc + "/stat")
	var boot int64 = -1
	for _, line := range strings.Split(stat, "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				boot = n
			}
		}
	}
	if boot < 0 {
		return time.Time{}, false
	}
	paths, _ := filepath.Glob(proc + "/[0-9]*/comm")
	var newest time.Time
	found := false
	for _, p := range paths {
		if comm, ok := htcep.Read(p); !ok || strings.TrimSpace(comm) != name {
			continue
		}
		s, _ := htcep.Read(filepath.Join(filepath.Dir(p), "stat"))
		fields := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		if len(fields) < 20 {
			continue
		}
		ticks, err := strconv.ParseInt(fields[19], 10, 64) // starttime, in the kernel's 100 ticks a second
		if err != nil {
			continue
		}
		if t := time.Unix(boot, 0).Add(time.Duration(ticks) * 10 * time.Millisecond); !found || t.After(newest) {
			newest, found = t, true
		}
	}
	return newest, found
}

// current is whether what was written at a time was written by the process
// of a name that runs now.
func current(at time.Time, name string) bool {
	since, ok := started(name)
	return ok && !at.IsZero() && !at.Before(since.Add(-slack))
}

// timeOf is when a line of the broker's was written, or the zero time.
func timeOf(line string) time.Time {
	m := brokerTime.FindStringSubmatch(line)
	if m == nil {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, m[1])
	return t
}

// history is a log, followed from the start of its rotation to the other
// name.
type history struct {
	log    *logs.Follower
	before []string
}

func newHistory(path string) history {
	h := history{log: logs.NewFollower(path, false)}
	if text, ok := htcep.Read(path + ".old"); ok {
		h.before = strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	}
	return h
}

// lines are those written since the last call.
func (h *history) lines() []string {
	found := slices.Concat(h.before, h.log.Lines())
	h.before = nil
	return found
}

// answers is whether Docker's driver for the VPN answers.
func answers() bool {
	client := &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true, DisableCompression: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", pluginSocket)
		},
	}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://plugin/Plugin.Activate", http.NoBody)
	if err != nil {
		return false
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false
	}
	return implementsDriver(body)
}

// implementsDriver is whether a plugin's answer to Plugin.Activate says it
// is a network driver.
func implementsDriver(body []byte) bool {
	var answer struct{ Implements []string }
	return json.Unmarshal(body, &answer) == nil && slices.Contains(answer.Implements, "NetworkDriver")
}

// brokerRuns is whether the broker is running here. A connection would count
// as a job's, so it only looks.
func brokerRuns() bool {
	if _, err := os.Stat(brokerSocket); err != nil {
		return false
	}
	paths, _ := filepath.Glob(procs)
	for _, p := range paths {
		if comm, ok := htcep.Read(p); ok && strings.TrimSpace(comm) == "htc-ccb" {
			return true
		}
	}
	return false
}

// askBroker asks the broker at a socket whether it is registered with every
// upstream it has, and whether it can say: a broker too old to say answers
// with a report and no upstreams. One that does not answer, or has no
// upstream, is not registered.
func askBroker(path string) (registered, says bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return false, true
	}
	defer func() { _ = c.Close() }()
	if deadline, _ := ctx.Deadline(); c.SetDeadline(deadline) != nil {
		return false, true
	}
	return exchange(c)
}

// exchange is askBroker's query and its answer on a connection.
func exchange(c io.ReadWriter) (registered, says bool) {
	if _, err := io.WriteString(c, `{"upstreams_only": true}`+"\n"); err != nil {
		return false, true
	}
	var reply struct {
		Report    json.RawMessage `json:"report"`
		Upstreams []upstream      `json:"upstreams"`
	}
	if json.NewDecoder(io.LimitReader(c, 16<<20)).Decode(&reply) != nil {
		return false, true
	}
	if reply.Upstreams == nil && reply.Report != nil {
		return false, false
	}
	return len(reply.Upstreams) > 0 && !slices.ContainsFunc(reply.Upstreams, upstream.down), true
}

// upstream is one upstream of the broker as it reports it.
type upstream struct {
	State string `json:"state"`
}

func (u upstream) down() bool { return u.State != "Connected" }

// farEnd is whether the broker is registered with the one at the other end.
type farEnd struct {
	history
	ask       func() (registered, says bool)
	connected bool
	at        time.Time // when the broker's log said so
}

func newFarEnd(path string) *farEnd {
	return &farEnd{history: newHistory(path), ask: func() (bool, bool) { return askBroker(topSocket) }}
}

func (e *farEnd) update() bool {
	for _, line := range e.lines() {
		if m := state.FindStringSubmatchIndex(line); m != nil {
			e.connected, e.at = m[2] < 0, timeOf(line)
		}
	}
	if registered, says := e.ask(); says {
		return registered
	}
	// The broker's log, for a broker that does not say: kept until
	// linux/ccb.env names a golang-ccb release whose broker reports its
	// upstreams.
	return e.connected && current(e.at, brokerName)
}

// The shared port is told to reconfigure at once, then after first, then
// twice as long each time up to longest, until the daemons have an address
// from the pool's CCB.
const (
	first   = 30.0
	longest = 600.0
)

// poolCCB is whether the daemons have an address that the pool's CCB gave
// this machine.
type poolCCB struct {
	clock  func() float64
	told   *float64
	wait   float64
	reload func()
}

func newPoolCCB(clock func() float64) *poolCCB {
	return &poolCCB{clock: clock, wait: first, reload: func() {
		cmd := exec.CommandContext(context.Background(), "pkill", "-HUP", "-x", sharedPortName)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		_ = cmd.Run()
	}}
}

func (p *poolCCB) update() bool {
	if fi, err := os.Stat(sharedPortAd); err == nil && current(fi.ModTime(), sharedPortName) {
		ad, _ := htcep.Read(sharedPortAd)
		if m := myAddress.FindStringSubmatch(ad); m != nil && namesCCBID(m[1]) {
			p.told, p.wait = nil, first
			return true
		}
	}
	now := p.clock()
	if p.told == nil || now-*p.told >= p.wait {
		if p.told != nil {
			p.wait = math.Min(2*p.wait, longest)
		}
		p.told = &now
		p.reload()
	}
	return false
}

// namesCCBID is whether an address, without its angle brackets, has a CCB ID.
func namesCCBID(address string) bool {
	_, params, _ := strings.Cut(address, "?")
	for param := range strings.SplitSeq(params, "&") {
		if name, value, _ := strings.Cut(param, "="); name == "CCBID" && value != "" {
			return true
		}
	}
	return false
}

// check is whether the broker is registered at the other end, and whether
// this machine can be reached through the pool's CCB; without
// USE_OUTBOUND_CCB it cannot.
func check(farEnd interface{ update() bool }, pool interface{ update() bool }, outbound bool) (bool, bool) {
	return farEnd.update(), outbound && pool.update()
}

func capital(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

// writeReport writes the report, which says how recent it is and what was
// found.
func writeReport(connected, reachable bool) error {
	text := fmt.Sprintf("Time = %s\nConnected = %s\nReachable = %s\n", htcep.FormatFloat(htcep.Uptime()), capital(connected), capital(reachable))
	if err := os.WriteFile(report+".new", []byte(text), 0o666); err != nil { // #nosec G306 -- read by the other containers
		return err
	}
	return os.Rename(report+".new", report)
}

// Main looks every 5 seconds, and writes the report while the broker and the
// driver are there. It stops only if the report cannot be written.
func Main([]string) int {
	start := time.Now()
	clock := func() float64 { return time.Since(start).Seconds() }
	far := newFarEnd(filepath.Join(htcep.Logs, "CcbLog"))
	pool := newPoolCCB(clock)
	outbound, readAt := false, math.Inf(-1)
	for {
		if clock()-readAt >= 60 {
			readAt = clock()
			if found := htcep.Settings(); len(found) > 0 {
				outbound = strings.ToLower(found["OUTBOUND_CCB"]) == "true"
			}
		}
		connected, reachable := check(far, pool, outbound)
		if brokerRuns() && answers() {
			if err := writeReport(connected, reachable); err != nil {
				fmt.Fprintf(os.Stderr, "vpn-check: %v\n", err)
				return 1
			}
		}
		time.Sleep(5 * time.Second)
	}
}
