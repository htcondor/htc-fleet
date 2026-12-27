// Package vpncheck sees every few seconds whether Docker's driver for the
// jobs' VPN answers and the broker it needs is running here. While they do
// not, no job starts and a running one leaves. While the broker is not
// registered with the one at the other end, no job starts.
//
// With USE_OUTBOUND_CCB it also sees whether the pool's CCB has given this
// machine an address, and that the daemons get it.
package vpncheck

import (
	"bytes"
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
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/linux/htcep"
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
	var answer any
	if json.Unmarshal(body, &answer) != nil {
		return false
	}
	m, ok := answer.(map[string]any)
	if !ok {
		return false
	}
	switch implements := m["Implements"].(type) {
	case []any:
		return slices.Contains(implements, any("NetworkDriver"))
	case string:
		return strings.Contains(implements, "NetworkDriver")
	case map[string]any:
		_, ok := implements["NetworkDriver"]
		return ok
	}
	return false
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

// follower follows a log file through its rotation to another name.
type follower struct {
	path string
	file *os.File
	rest []byte
}

func follow(path string) *follower {
	f := &follower{path: path}
	f.open()
	return f
}

func (f *follower) open() {
	file, err := os.Open(f.path)
	if err != nil {
		f.file = nil
		return
	}
	f.file = file
}

func (f *follower) read() [][]byte {
	data, _ := io.ReadAll(f.file)
	parts := bytes.Split(append(f.rest, data...), []byte("\n"))
	f.rest = slices.Clone(parts[len(parts)-1])
	return parts[:len(parts)-1]
}

// lines are what has been written since the last call.
func (f *follower) lines() [][]byte {
	if f.file == nil {
		if f.open(); f.file == nil {
			return nil
		}
	}
	moved := false
	if now, err := os.Stat(f.path); err == nil {
		if open, err := f.file.Stat(); err == nil {
			moved = !os.SameFile(now, open)
		}
	}
	found := f.read() // after looking, so that nothing is left in a file that has moved
	if moved {
		_ = f.file.Close()
		f.rest = nil
		if f.open(); f.file != nil {
			found = append(found, f.read()...)
		}
	}
	return found
}

func (f *follower) close() {
	if f.file != nil {
		_ = f.file.Close()
	}
}

// farEnd is whether the broker says in its log that the other end has it
// registered.
type farEnd struct {
	log       *follower
	connected bool
}

func (e *farEnd) update() bool {
	for _, line := range e.log.lines() {
		if m := state.FindSubmatchIndex(line); m != nil {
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
	log    *follower
	ccbid  string
	clock  func() float64
	told   *float64
	wait   float64
	reload func()
}

func newPoolCCB(path string, clock func() float64) *poolCCB {
	return &poolCCB{log: follow(path), clock: clock, wait: first, reload: func() {
		cmd := exec.CommandContext(context.Background(), "pkill", "-HUP", "-x", "condor_shared_p")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		_ = cmd.Run()
	}}
}

func (p *poolCCB) update() bool {
	for _, line := range p.log.lines() {
		m := registration.FindSubmatchIndex(line)
		if m == nil {
			continue
		}
		ccbid := ""
		if m[2] >= 0 {
			ccbid = htcep.Decode(line[m[2]:m[3]])
		}
		if ccbid != p.ccbid {
			p.told, p.wait = nil, first
		}
		p.ccbid = ccbid
	}
	if p.ccbid == "" {
		return false
	}
	ad, ok := htcep.Read(sharedPortAd)
	if !ok || !utf8.ValidString(ad) {
		ad = ""
	}
	ad = strings.ReplaceAll(strings.ReplaceAll(ad, "\r\n", "\n"), "\r", "\n")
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

// formatFloat writes a number as Python's repr does.
func formatFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 0):
		if f > 0 {
			return "inf"
		}
		return "-inf"
	}
	if a := math.Abs(f); a == 0 || a >= 1e-4 && a < 1e16 {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	}
	return strconv.FormatFloat(f, 'e', -1, 64)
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
	text := fmt.Sprintf("Time = %s\nConnected = %s\nReachable = %s\n", formatFloat(htcep.Uptime()), capital(connected), capital(reachable))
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
	far := &farEnd{log: follow(filepath.Join(htcep.Logs, "CcbLog"))}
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

// unquote replaces each %xx escape by the byte it stands for, and reads the
// bytes of each run of ASCII as UTF-8.
func unquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var out strings.Builder
	for len(s) > 0 {
		n := 0
		for n < len(s) && s[n] < 0x80 {
			n++
		}
		if n == 0 {
			for n < len(s) && s[n] >= 0x80 {
				n++
			}
			out.WriteString(s[:n])
		} else {
			out.WriteString(htcep.Decode(unescape(s[:n])))
		}
		s = s[n:]
	}
	return out.String()
}

func unescape(s string) []byte {
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			v, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
			b = append(b, byte(v))
			i += 2
			continue
		}
		b = append(b, s[i])
	}
	return b
}

func isHex(c byte) bool { return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F' }
