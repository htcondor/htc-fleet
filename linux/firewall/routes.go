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
	"encoding/binary"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/htcondor/htc-fleet/internal/nets"
)

// Netlink, from linux/netlink.h and linux/rtnetlink.h. The numbers are the
// kernel's, so that this builds everywhere.
const (
	nlmsgError    = 2
	nlmsgDone     = 3
	nlmFRequest   = 0x1
	nlmFDump      = 0x300
	nlmFDumpIntr  = 0x10
	rtmNewLink    = 16
	rtmGetLink    = 18
	rtmNewAddr    = 20
	rtmGetAddr    = 22
	rtmNewRoute   = 24
	rtmGetRoute   = 26
	ifaAddress    = 1
	ifaLocal      = 2
	rtaDst        = 1
	rtaOif        = 4
	rtaGateway    = 5
	rtaMultipath  = 9
	rtaTable      = 15
	rtnUnicast    = 1
	rtnLocal      = 2
	rtScopeLink   = 253
	iflaIfname    = 3
	iflaLinkinfo  = 18
	iflaInfoKind  = 1
	iffLoopback   = 0x8
	iffPointToPnt = 0x10
	afInet        = 2
)

// ifname matches the interface names that the rules may name; a gateway on
// one named otherwise is no way out.
var ifname = regexp.MustCompile(`\A[A-Za-z0-9_.:@-]{1,15}\z`)

// Message is a netlink message.
type Message struct {
	Type, Flags uint16
	Payload     []byte
}

// Messages are the netlink messages in what one read returned. A message
// that is cut short ends them.
func Messages(data []byte) []Message {
	var out []Message
	for offset := 0; offset+16 <= len(data); {
		length := int(binary.NativeEndian.Uint32(data[offset:]))
		if length < 16 || offset+length > len(data) {
			break
		}
		out = append(out, Message{
			Type:    binary.NativeEndian.Uint16(data[offset+4:]),
			Flags:   binary.NativeEndian.Uint16(data[offset+6:]),
			Payload: data[offset+16 : offset+length],
		})
		offset += (length + 3) &^ 3
	}
	return out
}

// Attribute is a netlink attribute.
type Attribute struct {
	Type  uint16
	Value []byte
}

// Attributes are the netlink attributes in data. One that is cut short ends
// them.
func Attributes(data []byte) []Attribute {
	var out []Attribute
	for offset := 0; offset+4 <= len(data); {
		length := int(binary.NativeEndian.Uint16(data[offset:]))
		if length < 4 || offset+length > len(data) {
			break
		}
		out = append(out, Attribute{binary.NativeEndian.Uint16(data[offset+2:]) & 0x3fff, data[offset+4 : offset+length]})
		offset += (length + 3) &^ 3
	}
	return out
}

// Hop is a way a route goes: the index of an interface, and the gateway
// there, if there is one. An index of 0 is an interface that the route does
// not name, as a route over a nexthop object does not.
type Hop struct {
	Index   int32
	Gateway netip.Addr
}

// Route is a route.
type Route struct {
	Destination netip.Prefix
	Kind, Scope uint8
	Table       uint32
	Hops        []Hop
}

// Equal is whether two routes are the same.
func (r Route) Equal(o Route) bool {
	return r.Destination == o.Destination && r.Kind == o.Kind && r.Scope == o.Scope && r.Table == o.Table && slices.Equal(r.Hops, o.Hops)
}

// Gateways are the gateways of the ways a route goes.
func (r Route) Gateways() []netip.Addr {
	var out []netip.Addr
	for _, h := range r.Hops {
		if h.Gateway.IsValid() {
			out = append(out, h.Gateway)
		}
	}
	return out
}

// addressOf reads an address of the family of size, or is false.
func addressOf(b []byte, size int) (netip.Addr, bool) {
	if len(b) != size {
		return netip.Addr{}, false
	}
	a, _ := netip.AddrFromSlice(b)
	return a, true
}

// ParseRoute reads a route from an RTM_NEWROUTE message.
func ParseRoute(payload []byte) (Route, error) {
	if len(payload) < 12 {
		return Route{}, fmt.Errorf("a route message of %d bytes is too short", len(payload))
	}
	size := 16
	if payload[0] == afInet {
		size = 4
	}
	dstLen := int(payload[1])
	r := Route{Scope: payload[6], Kind: payload[7], Table: uint32(payload[4])}
	var gateway netip.Addr
	var oif int32
	var hops []Hop
	found := false
	for _, a := range Attributes(payload[12:]) {
		switch v := a.Value; {
		case a.Type == rtaDst && len(v) == size:
			addr, _ := addressOf(v, size)
			if dstLen > addr.BitLen() {
				return Route{}, fmt.Errorf("a route to %v/%d is not to a network", addr, dstLen)
			}
			r.Destination, found = netip.PrefixFrom(addr, dstLen).Masked(), true
		case a.Type == rtaOif && len(v) == 4:
			oif = int32(binary.NativeEndian.Uint32(v)) // #nosec G115 -- an interface index
		case a.Type == rtaGateway && len(v) == size:
			gateway, _ = addressOf(v, size)
		case a.Type == rtaMultipath:
			hops = append(hops, nexthops(v, size)...)
		case a.Type == rtaTable && len(v) == 4:
			r.Table = binary.NativeEndian.Uint32(v)
		}
	}
	if !found {
		r.Destination = netip.PrefixFrom(netip.AddrFrom4([4]byte{}), 0)
		if size == 16 {
			r.Destination = netip.PrefixFrom(netip.IPv6Unspecified(), 0)
		}
	}
	r.Hops = hops
	if len(hops) == 0 {
		r.Hops = []Hop{{oif, gateway}}
	}
	return r, nil
}

// nexthops reads RTA_MULTIPATH: rtnexthop structures, each followed by its
// attributes.
func nexthops(v []byte, size int) []Hop {
	var out []Hop
	for offset := 0; offset+8 <= len(v); {
		length := int(binary.NativeEndian.Uint16(v[offset:]))
		if length < 8 || offset+length > len(v) {
			break
		}
		h := Hop{Index: int32(binary.NativeEndian.Uint32(v[offset+4:]))} // #nosec G115 -- an interface index
		for _, a := range Attributes(v[offset+8 : offset+length]) {
			if g, ok := addressOf(a.Value, size); a.Type == rtaGateway && ok {
				h.Gateway = g
				break
			}
		}
		out = append(out, h)
		offset += (length + 3) &^ 3
	}
	return out
}

// Link is an interface.
type Link struct {
	Name  string
	Flags uint32
	// Kind is its driver's kind, as ip -d link names it: tun (tap
	// interfaces too), wireguard, gre, vxlan, bridge, veth and so on. It is
	// "" for network hardware.
	Kind string
}

// ParseLink reads an interface from an RTM_NEWLINK message of at least 16
// bytes: its index, name, flags and kind.
func ParseLink(payload []byte) (int32, Link) {
	index := int32(binary.NativeEndian.Uint32(payload[4:])) // #nosec G115 -- an interface index
	l := Link{Flags: binary.NativeEndian.Uint32(payload[8:])}
	for _, a := range Attributes(payload[16:]) {
		switch a.Type {
		case iflaIfname:
			l.Name, _, _ = strings.Cut(string(a.Value), "\x00")
		case iflaLinkinfo:
			for _, info := range Attributes(a.Value) {
				if info.Type == iflaInfoKind {
					l.Kind, _, _ = strings.Cut(string(info.Value), "\x00")
				}
			}
		}
	}
	return index, l
}

// Tunnel is whether jobs may not leave through an interface: one that is
// point-to-point, of a kind that nets.WayOutKind refuses, such as tun (tap
// interfaces too), wireguard, gre or vxlan, or not in links.
func Tunnel(links map[int32]Link, i int32) bool {
	l, known := links[i]
	ptp := l.Flags&iffPointToPnt != 0 && l.Flags&iffLoopback == 0
	return !known || ptp || !nets.WayOutKind(l.Kind)
}

// ParseAddress reads an address from an RTM_NEWADDR message: the index of
// its interface, and the address with the length of its network. It is false
// for a message too short to say.
func ParseAddress(payload []byte) (int32, netip.Prefix, bool) {
	if len(payload) < 8 {
		return 0, netip.Prefix{}, false
	}
	size := 16
	if payload[0] == afInet {
		size = 4
	}
	index := int32(binary.NativeEndian.Uint32(payload[4:])) // #nosec G115 -- an interface index
	var address, local netip.Addr
	for _, a := range Attributes(payload[8:]) {
		switch v, ok := addressOf(a.Value, size); {
		case !ok:
		case a.Type == ifaAddress:
			address = v
		case a.Type == ifaLocal:
			local = v
		}
	}
	if local.IsValid() {
		address = local
	}
	if !address.IsValid() || int(payload[1]) > address.BitLen() {
		return 0, netip.Prefix{}, false
	}
	return index, netip.PrefixFrom(address, int(payload[1])), true
}

// ParsePeer reads the far end of a point-to-point address from an
// RTM_NEWADDR message: its IFA_ADDRESS where that is not its IFA_LOCAL. It is
// false for any other address.
func ParsePeer(payload []byte) (netip.Addr, bool) {
	size := 16
	if payload[0] == afInet {
		size = 4
	}
	var address, local []byte
	if len(payload) > 8 {
		for _, a := range Attributes(payload[8:]) {
			switch {
			case len(a.Value) != size:
			case a.Type == ifaAddress:
				address = a.Value
			case a.Type == ifaLocal:
				local = a.Value
			}
		}
	}
	if address == nil || local == nil || string(address) == string(local) {
		return netip.Addr{}, false
	}
	return addressOf(address, size)
}

// Nexthop is a gateway and the interface it is reached through.
type Nexthop struct {
	Interface string
	Gateway   netip.Addr
}

// Network is what the rules need of this machine's routes, interfaces and
// addresses.
type Network struct {
	// Gateways are the addresses of Nexthops.
	Gateways []netip.Addr
	// Nexthops are the gateways that jobs may leave through: those of the
	// routes that the kernel chooses for the internet, after its policy
	// rules, reached through an interface that is not a tunnel and whose
	// name the rules may hold, and neither reached through a tunnel too nor
	// a far end.
	Nexthops []Nexthop
	// RefusedGateways are every gateway, and the far ends of point-to-point
	// addresses.
	RefusedGateways []netip.Addr
	// Local are the networks the machine is directly on, which routes
	// without a gateway lead to through interfaces that are not tunnels.
	Local []netip.Prefix
	// BareDefault is whether a default route has no gateway or goes through
	// a tunnel, so that jobs cannot use it.
	BareDefault bool
	// Tunnels are the names of the tunnels that a route leads through,
	// other than to their far ends alone.
	Tunnels []string
	// Tunnelled are the networks that routes lead to through a tunnel.
	Tunnelled []netip.Prefix
	// Multipath are those of them whose routes also go other ways, which
	// the rules refuse outright.
	Multipath []netip.Prefix
}

// multicastNet is whether a network holds multicast addresses alone: its
// first and last addresses are in 224.0.0.0/4, or ff00::/8, or are
// IPv4-mapped addresses in 224.0.0.0/4.
func multicastNet(p netip.Prefix) bool {
	first := p.Addr()
	last := first.As16()
	if first.Is4() {
		b := first.As4()
		for i := p.Bits(); i < 32; i++ {
			b[i/8] |= 0x80 >> (i % 8)
		}
		return first.IsMulticast() && netip.AddrFrom4(b).IsMulticast()
	}
	for i := p.Bits(); i < 128; i++ {
		last[i/8] |= 0x80 >> (i % 8)
	}
	return first.IsMulticast() && netip.AddrFrom16(last).IsMulticast()
}

// wayOut are the gateways of the unicast routes of ways, with the interfaces
// they are reached through, other than tunnels.
func wayOut(ways []Route, links map[int32]Link) map[Nexthop]bool {
	out := map[Nexthop]bool{}
	for _, r := range ways {
		for _, h := range r.Hops {
			if r.Kind == rtnUnicast && h.Gateway.IsValid() && !Tunnel(links, h.Index) {
				out[Nexthop{links[h.Index].Name, h.Gateway}] = true
			}
		}
	}
	return out
}

// NetworkState works out what the rules need of this machine's routes,
// interfaces and the far ends of its point-to-point addresses. ways are the
// routes that the kernel chooses for the internet, as Ways finds them. Each
// way a route goes is judged by its interface, which Tunnel decides on. Only
// the gateways of ways lead out: a gateway that another route names, such
// as one that a VPN on the LAN adds, does not, nor does one of a default
// route that the policy rules pass over, as wg-quick's do.
func NetworkState(routes, ways []Route, links map[int32]Link, farEnds []netip.Addr) Network {
	ends := map[netip.Addr]bool{}
	refused := map[netip.Addr]bool{}
	for _, e := range farEnds {
		ends[e], refused[e] = true, true
	}
	tunnel := func(i int32) bool { return Tunnel(links, i) }
	through := map[netip.Addr]bool{}
	local, tunnelled, multipath := map[netip.Prefix]bool{}, map[netip.Prefix]bool{}, map[netip.Prefix]bool{}
	used := map[string]bool{}
	var n Network
	out := wayOut(ways, links)
	for _, r := range slices.Concat(routes, ways) {
		for _, h := range r.Hops {
			if !h.Gateway.IsValid() {
				continue
			}
			refused[h.Gateway] = true
			if tunnel(h.Index) {
				through[h.Gateway] = true
			}
		}
	}
	for _, r := range routes {
		d := r.Destination
		if r.Kind != rtnUnicast {
			continue
		}
		var tunnels []int32
		for _, h := range r.Hops {
			if tunnel(h.Index) {
				tunnels = append(tunnels, h.Index)
			}
		}
		switch {
		case len(tunnels) > 0:
			if d.Bits() == 0 {
				n.BareDefault = true
			}
			// A route to the far end alone does not count as one through
			// the tunnel.
			if multicastNet(d) || d.IsSingleIP() && ends[d.Addr()] {
				continue
			}
			for _, i := range tunnels {
				if l, ok := links[i]; ok {
					used[l.Name] = true
				}
			}
			tunnelled[d] = true
			if len(r.Hops) > 1 {
				multipath[d] = true
			}
		case r.Scope == rtScopeLink && len(r.Gateways()) == 0:
			if d.Bits() != 0 {
				local[d] = true
			} else {
				n.BareDefault = true
			}
		}
	}
	for h := range out {
		if !through[h.Gateway] && !ends[h.Gateway] && ifname.MatchString(h.Interface) {
			n.Nexthops = append(n.Nexthops, h)
		}
	}
	slices.SortFunc(n.Nexthops, func(a, b Nexthop) int {
		if c := a.Gateway.Compare(b.Gateway); c != 0 {
			return c
		}
		return strings.Compare(a.Interface, b.Interface)
	})
	for _, h := range n.Nexthops {
		n.Gateways = append(n.Gateways, h.Gateway)
	}
	n.Gateways = slices.Compact(n.Gateways)
	n.RefusedGateways = sortedAddrs(refused)
	n.Local = sortedPrefixes(local)
	for name := range used {
		n.Tunnels = append(n.Tunnels, name)
	}
	slices.Sort(n.Tunnels)
	n.Tunnelled = sortedPrefixes(tunnelled)
	n.Multipath = sortedPrefixes(multipath)
	return n
}

func sortedAddrs(set map[netip.Addr]bool) []netip.Addr {
	var out []netip.Addr
	for a := range set {
		out = append(out, a)
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return out
}

func sortedPrefixes(set map[netip.Prefix]bool) []netip.Prefix {
	var out []netip.Prefix
	for p := range set {
		out = append(out, p)
	}
	slices.SortFunc(out, netip.Prefix.Compare)
	return out
}
