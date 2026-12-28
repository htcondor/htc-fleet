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
)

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
	log       *logs.Follower
	connected bool
}

func (e *farEnd) update() bool {
	for _, line := range e.log.Lines() {
		if m := state.FindStringSubmatchIndex(line); m != nil {
			e.connected = m[2] < 0
		}
	}
	return e.connected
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
	log    *logs.Follower
	ccbid  string
	clock  func() float64
	told   *float64
	wait   float64
	reload func()
}

func newPoolCCB(path string, clock func() float64) *poolCCB {
	return &poolCCB{log: logs.NewFollower(path, false), clock: clock, wait: first, reload: func() {
		cmd := exec.CommandContext(context.Background(), "pkill", "-HUP", "-x", "condor_shared_p")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		_ = cmd.Run()
	}}
}

func (p *poolCCB) update() bool {
	for _, line := range p.log.Lines() {
		m := registration.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ccbid := m[1]
		if ccbid != p.ccbid {
			p.told, p.wait = nil, first
		}
		p.ccbid = ccbid
	}
	if p.ccbid == "" {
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
	far := &farEnd{log: logs.NewFollower(filepath.Join(htcep.Logs, "CcbLog"), false)}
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
