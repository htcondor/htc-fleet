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
// With USE_OUTBOUND_CCB it also sees whether the pool's CCB has given this
// machine an address, and that the daemons get it.
//
// Both are read from the logs of the broker and of the shared port, from the
// start of each log's rotation to the other name and on: what a log says
// counts only if the process that writes it, now running, wrote it, so that
// neither what a process said before it stopped nor what one said before the
// container started again counts.
package vpncheck

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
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
	registration = regexp.MustCompile(`CCBListener: registered with CCB server .* as ccbid ([^ \t\n\r\f\v]+)|STARTING UP`)
	myAddress    = regexp.MustCompile(`(?m)^MyAddress = "<(.*)>"$`)
	// The times of the broker's lines and of HTCondor's
	brokerTime = regexp.MustCompile(`(?:^|\s)time=(\S+)`)
	stampTime  = regexp.MustCompile(`^[0-9]{2}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}`)
)

// The processes that write the logs, as /proc names them
const (
	brokerName     = "htc-ccb"
	sharedPortName = "condor_shared_p"
)

// slack is how much sooner than a process started a line of its may seem to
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

// current is whether a line written at a time was written by the process of
// a name that runs now.
func current(at time.Time, name string) bool {
	since, ok := started(name)
	return ok && !at.IsZero() && !at.Before(since.Add(-slack))
}

// timeOf is when a line of the broker's, or of HTCondor's, was written, or
// the zero time.
func timeOf(line string) time.Time {
	if m := brokerTime.FindStringSubmatch(line); m != nil {
		t, _ := time.Parse(time.RFC3339Nano, m[1])
		return t
	}
	t, _ := time.ParseInLocation("01/02/06 15:04:05", stampTime.FindString(line), time.Local)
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

// farEnd is whether the broker says in its log that the other end has it
// registered.
type farEnd struct {
	history
	connected bool
	at        time.Time // when the broker said so
}

func newFarEnd(path string) *farEnd { return &farEnd{history: newHistory(path)} }

func (e *farEnd) update() bool {
	for _, line := range e.lines() {
		if m := state.FindStringSubmatchIndex(line); m != nil {
			e.connected, e.at = m[2] < 0, timeOf(line)
		}
	}
	return e.connected && current(e.at, brokerName)
}

// The shared port is told to reconfigure at once, then after first, then
// twice as long each time up to longest, until the daemons have the address
// or the CCB gives another.
const (
	first   = 30.0
	longest = 600.0
)

// poolCCB is whether the daemons have the address that the pool's CCB gave
// this machine.
type poolCCB struct {
	history
	ccbid  string
	at     time.Time // when the shared port said so
	clock  func() float64
	told   *float64
	wait   float64
	reload func()
}

func newPoolCCB(path string, clock func() float64) *poolCCB {
	return &poolCCB{history: newHistory(path), clock: clock, wait: first, reload: func() {
		cmd := exec.CommandContext(context.Background(), "pkill", "-HUP", "-x", "condor_shared_p")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		_ = cmd.Run()
	}}
}

func (p *poolCCB) update() bool {
	for _, line := range p.lines() {
		m := registration.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ccbid := m[1]
		if ccbid != p.ccbid {
			p.told, p.wait = nil, first
		}
		p.ccbid, p.at = ccbid, timeOf(line)
	}
	if p.ccbid == "" || !current(p.at, sharedPortName) {
		return false
	}
	ad, _ := htcep.Read(sharedPortAd)
	if m := myAddress.FindStringSubmatch(ad); m != nil && holds(unquote(m[1]), p.ccbid) {
		p.told, p.wait = nil, first
		return true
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

// holds is whether an address names a CCB ID: followed by & or a space, or
// at its end.
func holds(address, ccbid string) bool {
	for i := 0; i+len(ccbid) <= len(address); i++ {
		if !strings.HasPrefix(address[i:], ccbid) {
			continue
		}
		rest := address[i+len(ccbid):]
		if rest == "" || rest == "\n" || rest[0] == '&' || rest[0] == ' ' {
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
	pool := newPoolCCB(filepath.Join(htcep.Logs, "SharedPortLog"), clock)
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

// unquote replaces each %xx escape by the byte it stands for, if all can be.
func unquote(s string) string {
	if u, err := url.PathUnescape(s); err == nil {
		return u
	}
	return s
}
