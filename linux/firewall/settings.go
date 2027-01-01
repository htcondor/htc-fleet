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

package firewall

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/internal/nets"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// Fresh is how long Windows' report stays good.
const Fresh = 15 * time.Second

var (
	// Conf is the rendered network file, of NAME=value lines.
	Conf = envOr("HTC_EP_CONF", "/etc/htc-ep/network")
	// Windows is where Windows' report is; it is there only in WSL.
	Windows = envOr("HTC_EP_WINDOWS", "/run/htc-wsl")
	// ResolvConfs are where the name servers are: the first that can be
	// read. The first is the fleet agent's copy of those that Docker gives
	// containers, which it keeps current; the others are what this
	// container sees without it, of which /etc/resolv.conf is as it was when
	// the container started.
	ResolvConfs = []string{"/run/htc-zygote/host/resolv.conf", "/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"}
)

func envOr(name, otherwise string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return otherwise
}

// readSettings reads the rendered network file's NAME=value settings, each
// split at commas and spaces. A file that cannot be read is an error.
func readSettings() (map[string][]string, error) {
	b, err := os.ReadFile(Conf) // #nosec G304 -- the rendered network file
	if err != nil {
		return nil, fmt.Errorf("the settings cannot be read: %w", err)
	}
	out := map[string][]string{}
	for line := range strings.Lines(string(b)) {
		name, v, ok := strings.Cut(line, "=")
		if _, seen := out[name]; ok && !seen {
			out[name] = strings.Fields(strings.ReplaceAll(v, ",", " "))
		}
	}
	return out, nil
}

// Setting is a NAME=value setting of the rendered network file, split at
// commas and spaces; none if the file cannot be read.
func Setting(name string) []string {
	found, _ := readSettings()
	return found[name]
}

// Networks are the networks named, of one IP version. A name that is not a
// network is an error, so that the rules are not loaded without it.
func Networks(texts []string, version int) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, t := range texts {
		n, err := nets.One(t)
		if err != nil {
			return nil, err
		}
		if n.Addr().Is4() == (version == 4) {
			out = append(out, n)
		}
	}
	return out, nil
}

// Remember is how long a name's last addresses stand in for it while it
// cannot be looked up.
const Remember = 10 * time.Minute

var (
	resolve = func(ctx context.Context, name string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip4", name)
	}
	clock = time.Now

	answersMu sync.Mutex
	answers   = map[string]answer{} // the last addresses found of each name
)

type answer struct {
	addrs []netip.Addr
	at    time.Time
}

// Lookup gives the IPv4 addresses of a name. If it cannot be looked up in 5
// seconds, they are those it last had, if that was less than Remember ago,
// and otherwise none.
func Lookup(name string) []netip.Addr {
	if name == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	found, err := resolve(ctx, name)
	now := clock()
	answersMu.Lock()
	defer answersMu.Unlock()
	for n, a := range answers {
		if now.Sub(a.at) >= Remember {
			delete(answers, n)
		}
	}
	if err != nil || len(found) == 0 {
		return slices.Clone(answers[name].addrs)
	}
	for i, a := range found {
		found[i] = a.Unmap()
	}
	slices.SortFunc(found, netip.Addr.Compare)
	found = slices.Compact(found)
	answers[name] = answer{slices.Clone(found), now}
	return found
}

// PoolName is the pool that the execution point reaches directly, or "" if
// it goes through the broker.
func PoolName() string {
	if slices.Equal(Setting("OUTBOUND_CCB"), []string{"true"}) {
		return ""
	}
	if found := Setting("POOL"); len(found) > 0 {
		return found[0]
	}
	return ""
}

// ports are the default ports of the broker's URL schemes.
var ports = map[string]int{"wss": 443, "https": 443, "ws": 80, "http": 80}

// BrokerHost is the broker's host and port, from its URL, or "" and 0 if
// there is none. A URL whose port cannot be told is an error.
func BrokerHost() (string, int, error) {
	found := Setting("BROKER")
	if len(found) == 0 {
		return "", 0, nil
	}
	u, err := url.Parse(found[0])
	if err != nil {
		return "", 0, err
	}
	port := ports[strings.ToLower(u.Scheme)]
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil || port > 65535 {
			return "", 0, fmt.Errorf("the broker %s has a port out of range", found[0])
		}
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || port == 0 {
		return "", 0, fmt.Errorf("the broker %s has no host or port", found[0])
	}
	return host, port, nil
}

// Broker is the broker's port and addresses, read together, and why they
// cannot be told, if they cannot.
type Broker struct {
	Port      int
	Addresses []netip.Addr
	Error     string
}

// Equal is whether two are the same.
func (b Broker) Equal(o Broker) bool {
	return b.Port == o.Port && b.Error == o.Error && slices.Equal(b.Addresses, o.Addresses)
}

// BrokerState reads the broker's URL and looks up its host.
func BrokerState() Broker {
	host, port, err := BrokerHost()
	if err != nil {
		return Broker{Error: err.Error()}
	}
	return Broker{Port: port, Addresses: Lookup(host)}
}

// WindowsReport is what Windows says of its networks: the networks to
// refuse, and whether its default route may be used.
type WindowsReport struct {
	Refused []netip.Prefix
	// NotLANs are Windows' own addresses and those of its networks that are
	// not its LANs, such as a VPN's: HTCondor's daemons do not reach access
	// points there either. A report that does not say which are its LANs
	// has every network here.
	NotLANs []netip.Prefix
	Usable  bool
}

// WindowsHost is what Windows says of its networks, or nil when this is not
// WSL. A report that is missing or old leaves the default route unusable.
func WindowsHost() (*WindowsReport, error) {
	return windowsHost(nil)
}

// windowsHost reads Windows' report as of now, in seconds since the machine
// started; nil is the uptime.
func windowsHost(now *float64) (*WindowsReport, error) {
	if fi, err := os.Stat(Windows); err != nil || !fi.IsDir() {
		return nil, nil
	}
	text, ok := htcep.Read(filepath.Join(Windows, "host"))
	if !ok {
		return &WindowsReport{}, nil
	}
	values := map[string]string{}
	for line := range strings.Lines(text) {
		if name, value, ok := strings.Cut(strings.TrimRight(line, "\r\n"), " = "); ok {
			values[name] = value
		}
	}
	list := func(name string) ([]netip.Prefix, error) {
		return Networks(strings.Fields(strings.ReplaceAll(values[name], ",", " ")), 4)
	}
	nets, err := list("HostNets")
	if err != nil {
		return nil, err
	}
	own, err := list("HostAddresses")
	if err != nil {
		return nil, err
	}
	lans, err := list("HostLANs")
	if err != nil {
		return nil, err
	}
	report := &WindowsReport{Refused: slices.Concat(nets, own)}
	for _, n := range nets {
		if !slices.Contains(lans, n) {
			report.NotLANs = append(report.NotLANs, n)
		}
	}
	report.NotLANs = append(report.NotLANs, own...)
	t, err := strconv.ParseFloat(values["Time"], 64)
	if err != nil {
		return report, nil
	}
	if now == nil {
		up := htcep.Uptime()
		now = &up
	}
	age := *now - t
	report.Usable = 0 <= age && age < Fresh.Seconds() && values["DefaultRouteOK"] == "True" && values["NetworkingMode"] == "nat"
	return report, nil
}

// Resolvers are this machine's own IPv4 name servers, to which Docker sends
// the containers' lookups.
func Resolvers() []netip.Addr {
	text := ""
	for _, path := range ResolvConfs {
		if syscall.Access(path, 4) == nil { // R_OK
			text, _ = htcep.Read(path)
			break
		}
	}
	found := map[netip.Addr]bool{}
	for line := range strings.Lines(text) {
		words := strings.Fields(line)
		if len(words) < 2 || words[0] != "nameserver" {
			continue
		}
		if a, err := netip.ParseAddr(words[1]); err == nil && a.Is4() && a.As4()[0] != 127 {
			found[a] = true
		}
	}
	return sortedAddrs(found)
}
