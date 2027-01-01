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

// Package firewall keeps the execution point and the jobs off this machine
// and its local networks.
//
//	firewall             load the rules once
//	firewall --print     print them instead
//	firewall --blocked   print the networks they block
//
// Jobs never reach this machine's networks, its own VPNs included. The
// exceptions: the networks of ALLOW_NETS, and the machine's resolvers on port
// 53, but only those on the machine itself, on the network of a way out, or
// reached through one of its gateways: not one behind a VPN, and none when
// there is no way out. The execution point, where HTCondor's daemons run,
// also reaches the broker on its port at its public addresses, or at those
// in ALLOW_NETS; and, unless HTCondor goes through the broker, the pool on
// port 9618 at any address, and access points on port 9618 out of the
// interface of a way out, on the LAN as well: not through a tunnel, nor at
// the gateways, in BLOCK_NETS, in the reserved ranges or, in WSL, at
// Windows itself or on its networks other than its LANs.
//
// The rules decide each packet as it comes, without a list of this machine's
// networks: a packet from the jobs or the execution point is let out only if
// the route it takes leads to a gateway of a route that the kernel chooses,
// after its policy rules, for the internet, through the interface it is on. A packet for a network
// the machine is directly on goes to its destination itself, not to a
// gateway, and is refused, even when the machine joined that network a moment
// ago; so is one that another route sends to another gateway. A gateway
// counts only if it is reached through an interface that is no tunnel: known,
// not point-to-point, and network hardware or a bridge, bond, VLAN, macvlan,
// ipvlan or veth interface, so that the tun, tap and WireGuard interfaces of
// VPNs never count, nor do kinds that are not known here; the far end of a
// point-to-point address never counts. A network that a route spreads over a
// tunnel and another way is refused outright. The gateways are the only
// list, and one that is missing refuses traffic rather than letting it
// through. guard keeps it current. The private, shared and reserved ranges,
// and the cloud's services for virtual machines, are refused wherever they
// lead. The exceptions come before all of that.
//
// In WSL, the only gateway is Windows, which passes traffic on to its own
// networks too. There Windows' report, /run/htc-wsl/host, lists the networks
// Windows reaches other than by its default route, and they are refused.
// Without a recent report, or when Windows' default route is not through its
// network hardware, as with a VPN that takes all traffic, there is no
// gateway: only the pool, the broker and the allowed networks can be
// reached.
//
// When the rules cannot be worked out, as when the settings cannot be read,
// rules that let nothing out but connections to the pool are loaded in
// their place.
package firewall

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	// Table is the rules' table, of the inet family.
	Table = "htc_ep"
	// Comment is on the table, followed by a nonce that is new with each
	// load.
	Comment = "htc-ep guard"
	jobs    = "chtc-jobs0"
)

// eps are the execution point's bridges: chtc-ep0 is an earlier release's,
// whose execution point may still be draining when these rules replace that
// release's.
var eps = []string{"htc-ep0", "chtc-ep0"}

// private are never reachable, whatever the routes say: the private, shared
// and reserved ranges, and the cloud's own services for a virtual machine.
// Those are at 169.254.169.254 on most clouds (AWS, Google, Azure, Oracle and
// others), and at 168.63.129.16 on Azure, which is a public address. IPv6,
// where AWS's are also at fd00:ec2::254, is dropped altogether.
var private = mustNetworks("0.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10",
	"169.254.0.0/16", "127.0.0.0/8", "192.0.0.0/24", "198.18.0.0/15", "224.0.0.0/4", "240.0.0.0/4", "168.63.129.16/32")

// privateUse are the ranges of private that a LAN may use, and so that
// HTCondor's daemons may find access points in.
var privateUse = mustNetworks("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10")

// reserved are the rest of private, which hold no access point.
var reserved = slices.DeleteFunc(slices.Clone(private), func(n netip.Prefix) bool { return slices.Contains(privateUse, n) })

func mustNetworks(texts ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(texts))
	for i, t := range texts {
		out[i] = netip.MustParsePrefix(t)
	}
	return out
}

// State is what the rules are made from. Equal states make the same rules.
type State struct {
	Network
	Pool      []netip.Addr
	Resolvers []netip.Addr
	// ResolverHops are the ways to the name servers that the rules let DNS
	// take, as ResolverHopsOf finds them.
	ResolverHops []ResolverHop
	// LocalResolvers are the name servers that are this machine itself.
	LocalResolvers []netip.Addr
	Allow          []netip.Prefix
	Block          []netip.Prefix
	BrokerPort     int
	// Broker are the broker's addresses that the execution point may reach:
	// its public ones, and those the owner allows.
	Broker []netip.Addr
	// Direct is whether HTCondor's daemons reach the pool and the access
	// points themselves, rather than through the broker.
	Direct bool
	// NotAccessPoints are where HTCondor's daemons may not reach an access
	// point, even out of a way out: the reserved ranges, BLOCK_NETS, the
	// networks spread over a tunnel, the gateways and the far ends of
	// point-to-point addresses, and, in WSL, Windows itself and its networks
	// other than its LANs.
	NotAccessPoints []netip.Prefix
}

// NewState works out the rules' state from the pool's addresses, the
// machine's routes, the routes the kernel chooses for the jobs' traffic,
// interfaces and the far ends of its point-to-point addresses, the broker
// and, in WSL, Windows' report; it reads the settings and the name servers.
// Settings that cannot be read are an error.
func NewState(pool []netip.Addr, routes []Route, toward Toward, links map[int32]Link, broker Broker, farEnds []netip.Addr,
	windows *WindowsReport) (*State, error) {
	ways, err := Ways(toward)
	if err != nil {
		return nil, err
	}
	s := &State{Network: NetworkState(routes, ways, links, farEnds)}
	found := map[netip.Addr]bool{}
	for _, a := range pool {
		found[a] = true
	}
	s.Pool = sortedAddrs(found)
	s.Resolvers = Resolvers()
	for _, r := range s.Resolvers {
		found, err := toward(r)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(found, func(f Route) bool { return f.Kind == rtnLocal }) {
			s.LocalResolvers = append(s.LocalResolvers, r)
		}
		s.ResolverHops = append(s.ResolverHops, s.ResolverHopsOf(r, found, links)...)
	}
	// Without the settings, the networks the owner blocks are not known.
	conf, err := readSettings()
	if err != nil {
		return nil, err
	}
	if s.Allow, err = Networks(conf["ALLOW_NETS"], 4); err != nil {
		return nil, err
	}
	if s.Block, err = Networks(conf["BLOCK_NETS"], 4); err != nil {
		return nil, err
	}
	s.Direct = !slices.Equal(conf["OUTBOUND_CCB"], []string{"true"})
	notAccessPoints := map[netip.Prefix]bool{}
	for _, n := range slices.Concat(reserved, s.Block, s.Multipath) {
		notAccessPoints[n] = true
	}
	for _, g := range s.RefusedGateways {
		notAccessPoints[netip.PrefixFrom(g, g.BitLen())] = true
	}
	if windows != nil {
		for _, n := range windows.NotLANs {
			notAccessPoints[n] = true
		}
	}
	s.NotAccessPoints = sortedPrefixes(notAccessPoints)
	if windows != nil {
		block := map[netip.Prefix]bool{}
		for _, n := range slices.Concat(s.Block, windows.Refused) {
			block[n] = true
		}
		s.Block = sortedPrefixes(block)
		if !windows.Usable {
			s.Nexthops, s.Gateways = nil, nil
		}
	}
	if broker.Error != "" {
		return nil, fmt.Errorf("%s", broker.Error)
	}
	s.BrokerPort = broker.Port
	// Only the broker's public addresses, and those the owner allows
	refused := s.Refused()
	addresses := map[netip.Addr]bool{}
	for _, a := range broker.Addresses {
		if within(a, s.Allow) || !within(a, refused) {
			addresses[a] = true
		}
	}
	s.Broker = sortedAddrs(addresses)
	return s, nil
}

// Closed is the state of rules that let the jobs and the execution point
// start nothing but connections to the pool: no gateway leads out, and no
// name server, allowed network or broker is reached. They are loaded in place
// of rules that cannot be worked out or loaded.
func Closed(pool []netip.Addr) *State {
	return &State{Pool: slices.Clone(pool)}
}

func within(a netip.Addr, nets []netip.Prefix) bool {
	return slices.ContainsFunc(nets, func(n netip.Prefix) bool { return n.Contains(a) })
}

// Equal is whether two states make the same rules.
func (s *State) Equal(o *State) bool {
	return s != nil && o != nil && Rules(s, Comment) == Rules(o, Comment)
}

// Refused are the networks that the broker may not be in: the private and
// reserved ranges, BLOCK_NETS, the networks this machine is on and the
// gateways.
func (s *State) Refused() []netip.Prefix {
	set := map[netip.Prefix]bool{}
	for _, n := range slices.Concat(private, s.Block, s.Local) {
		set[n] = true
	}
	for _, g := range s.RefusedGateways {
		set[netip.PrefixFrom(g, g.BitLen())] = true
	}
	return sortedPrefixes(set)
}

// Blocked are every network the rules keep the jobs from, those through
// point-to-point interfaces included, as the report gives them.
func (s *State) Blocked() string {
	set := map[netip.Prefix]bool{}
	for _, n := range slices.Concat(s.Refused(), s.Tunnelled) {
		set[n] = true
	}
	return joinPrefixes(sortedPrefixes(set), ",")
}

// Elements writes addresses as a set's elements.
func Elements(addrs []netip.Addr) string {
	out := make([]string, len(addrs))
	for i, a := range addrs {
		out[i] = a.String()
	}
	return strings.Join(out, ", ")
}

func joinPrefixes(nets []netip.Prefix, sep string) string {
	out := make([]string, len(nets))
	for i, n := range nets {
		out[i] = n.String()
	}
	return strings.Join(out, sep)
}

// Rules are the rules, as nft reads them, with a comment on the table.
func Rules(s *State, comment string) string {
	quoted := make([]string, len(eps))
	for i, e := range eps {
		quoted[i] = `"` + e + `"`
	}
	ep := strings.Join(quoted, ", ")
	bridges := ep + `, "` + jobs + `"`
	// Docker looks names up at this machine's own resolvers, which may be
	// on its networks, or the machine itself.
	exceptions := []string{"meta l4proto { tcp, udp } th dport 53 ip daddr . oifname . rt ip nexthop @resolvers accept"}
	resolvers, local := "", ""
	if elements := s.resolverHops(); len(elements) > 0 {
		resolvers = "elements = { " + strings.Join(elements, ", ") + " }"
	}
	if len(s.Nexthops) > 0 && len(s.LocalResolvers) > 0 {
		local = "iifname { " + bridges + " } ip daddr { " + Elements(s.LocalResolvers) + " } meta l4proto { tcp, udp } th dport 53 accept\n        "
	}
	// The pool and the broker may be on a network this machine is on, or in
	// a private range.
	if len(s.Pool) > 0 {
		exceptions = append(exceptions, "iifname { "+ep+" } ip daddr { "+Elements(s.Pool)+" } tcp dport 9618 accept")
	}
	// So may the access points whose schedds and shadows HTCondor's daemons
	// connect to, on the networks of a way out.
	if ways := s.wayOutInterfaces(); s.Direct && len(ways) > 0 {
		exceptions = append(exceptions, "iifname { "+ep+" } oifname { "+ways+" } ip daddr != @not_access_points tcp dport 9618 accept")
	}
	if len(s.Broker) > 0 && s.BrokerPort != 0 {
		exceptions = append(exceptions, "iifname { "+ep+" } ip daddr { "+Elements(s.Broker)+" } tcp dport "+
			strconv.Itoa(s.BrokerPort)+" accept")
	}
	if len(s.Allow) > 0 {
		exceptions = append(exceptions, "ip daddr { "+joinPrefixes(s.Allow, ", ")+" } accept")
	}
	// A network that a route spreads over a tunnel and another way is
	// refused outright.
	blocked := slices.Concat(private, s.Block, s.Multipath)
	nexthops := make([]string, len(s.Nexthops))
	for i, h := range s.Nexthops {
		nexthops[i] = `"` + h.Interface + `" . ` + h.Gateway.String()
	}
	gateways := ""
	if len(nexthops) > 0 {
		gateways = "elements = { " + strings.Join(nexthops, ", ") + " }"
	}
	// Earlier releases loaded these rules as the table chtc_spark, which the
	// first two lines remove: left in place, its old settings would still
	// apply to the jobs' network.
	return fmt.Sprintf(rulesText, Table, Table, Table, comment, joinPrefixes(blocked, ", "), gateways, resolvers,
		joinPrefixes(s.notAccessPoints(), ", "), strings.Join(exceptions, "\n        "), bridges, bridges, bridges, local, bridges)
}

// wayOutInterfaces are the interfaces of Nexthops, as a set's elements.
func (s *State) wayOutInterfaces() string {
	var names []string
	for _, h := range s.Nexthops {
		names = append(names, `"`+h.Interface+`"`)
	}
	slices.Sort(names)
	return strings.Join(slices.Compact(names), ", ")
}

// notAccessPoints are NotAccessPoints, or the reserved ranges for a state
// made without them, as Closed's is.
func (s *State) notAccessPoints() []netip.Prefix {
	if len(s.NotAccessPoints) == 0 {
		return reserved
	}
	return s.NotAccessPoints
}

// NameServers are the name servers that jobs may reach: with a way out,
// those that ResolverHops lead to and those that are this machine. A name
// server reached through a tunnel, such as a VPN's on a split tunnel or
// Tailscale's 100.100.100.100, is not.
func (s *State) NameServers() []netip.Addr {
	if len(s.Nexthops) == 0 {
		return nil
	}
	var out []netip.Addr
	for _, r := range s.Resolvers {
		if slices.Contains(s.LocalResolvers, r) || slices.ContainsFunc(s.ResolverHops, func(h ResolverHop) bool { return h.Server == r }) {
			out = append(out, r)
		}
	}
	return out
}

// ResolverHop is a way to a name server: the interface and the next hop.
type ResolverHop struct {
	Server netip.Addr
	Nexthop
}

// ResolverHopsOf are the ways to a name server that the rules let DNS take,
// of the routes that the kernel chooses for the jobs' traffic to it: through
// an interface that is not a tunnel and whose name the rules may hold, to a
// gateway of Nexthops on that interface or to the name server itself. A
// name server that the routes lead to otherwise, such as through a VPN, is
// not reached.
func (n *Network) ResolverHopsOf(server netip.Addr, found []Route, links map[int32]Link) []ResolverHop {
	var out []ResolverHop
	for _, r := range found {
		if r.Kind != rtnUnicast {
			continue
		}
		for _, h := range r.Hops {
			name := links[h.Index].Name
			if Tunnel(links, h.Index) || !ifname.MatchString(name) {
				continue
			}
			hop := Nexthop{name, server}
			if h.Gateway.IsValid() {
				hop.Gateway = h.Gateway
				if !slices.Contains(n.Nexthops, hop) {
					continue
				}
			}
			if !slices.Contains(out, ResolverHop{server, hop}) {
				out = append(out, ResolverHop{server, hop})
			}
		}
	}
	return out
}

// resolverHops are ResolverHops as elements of the set resolvers. Without a
// way out, there are none.
func (s *State) resolverHops() []string {
	if len(s.Nexthops) == 0 {
		return nil
	}
	hops := slices.Clone(s.ResolverHops)
	slices.SortFunc(hops, func(a, b ResolverHop) int {
		if c := a.Server.Compare(b.Server); c != 0 {
			return c
		}
		if c := strings.Compare(a.Interface, b.Interface); c != 0 {
			return c
		}
		return a.Gateway.Compare(b.Gateway)
	})
	var out []string
	for _, h := range slices.Compact(hops) {
		out = append(out, h.Server.String()+` . "`+h.Interface+`" . `+h.Gateway.String())
	}
	return out
}

const rulesText = `table inet chtc_spark {}
delete table inet chtc_spark
table inet %s {}
delete table inet %s
table inet %s {
    comment "%s"
    set blocked {
        type ipv4_addr
        flags interval
        auto-merge
        elements = { %s }
    }
    # The gateways of the routes the kernel chooses for the internet, not through a
    # tunnel, with the interface they lead out of
    set gateways {
        type ifname . ipv4_addr
        %s
    }
    # The ways to this machine's name servers: each, the interface of the route the
    # kernel chooses for the jobs to it, and the next hop, a gateway or the name server
    # itself
    set resolvers {
        type ipv4_addr . ifname . ipv4_addr
        %s
    }
    # Where HTCondor's daemons may not reach an access point, even out of a way out
    set not_access_points {
        type ipv4_addr
        flags interval
        auto-merge
        elements = { %s }
    }
    chain from_container {
        ct state established,related accept
        # This machine, and the ports that it publishes for containers
        fib daddr type { local, broadcast, multicast } reject with icmpx admin-prohibited
        ct status dnat reject with icmpx admin-prohibited
        meta nfproto ipv6 drop
        %s
        ip daddr @blocked reject with icmp admin-prohibited
        oifname . ip daddr @gateways reject with icmp admin-prohibited
        tcp dport 25 reject
        # Out through a gateway, or not at all
        oifname . rt ip nexthop @gateways accept
        reject with icmpx admin-prohibited
    }
    chain forward {
        type filter hook forward priority -10; policy accept;
        iifname { %s } jump from_container
        oifname { %s } ct state new drop
    }
    chain input {
        type filter hook input priority -10; policy accept;
        iifname { %s } ct state established,related accept
        %siifname { %s } reject
    }
}
`

// Current is this machine's state now, with the pool's and the broker's
// addresses.
func Current(pool []netip.Addr, broker Broker) (*State, error) {
	routes, err := Routes()
	if err != nil {
		return nil, err
	}
	links, err := Links()
	if err != nil {
		return nil, err
	}
	toward, err := Chooser(links)
	if err != nil {
		return nil, err
	}
	peers, err := Peers()
	if err != nil {
		return nil, err
	}
	windows, err := WindowsHost()
	if err != nil {
		return nil, err
	}
	return NewState(pool, routes, toward, links, broker, peers, windows)
}

// Nonce is a new nonce for the table's comment.
func Nonce() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Main loads the rules once, or prints them, or the networks they block.
func Main(args []string) int {
	if len(args) > 1 || len(args) == 1 && args[0] != "--blocked" && args[0] != "--print" {
		fmt.Fprintf(os.Stderr, "usage: %s [--print | --blocked]\n", name())
		return 1
	}
	pool := Lookup(PoolName())
	state, err := Current(pool, BrokerState())
	switch {
	case err != nil && len(args) == 0:
		// Rules that let nothing out, in place of those loaded before
		if _, closeErr := Load(Closed(pool), Nonce()); closeErr != nil {
			err = fmt.Errorf("%w; nor could rules that let nothing out be loaded: %w", err, closeErr)
		}
	case err != nil:
	case len(args) == 0:
		_, err = Load(state, Nonce())
	case args[0] == "--blocked":
		fmt.Println(state.Blocked())
	default:
		fmt.Print(Rules(state, Comment))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "firewall: %v\n", err)
		return 1
	}
	return 0
}

// name is how this program was run.
func name() string {
	if filepath.Base(os.Args[0]) == "htc-ep" {
		return os.Args[0] + " firewall"
	}
	return os.Args[0]
}
