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
	"encoding/binary"
	"errors"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/internal/nets"
)

func message(kind uint16, payload []byte, flags uint16) []byte {
	b := make([]byte, 16)
	binary.NativeEndian.PutUint32(b, uint32(16+len(payload)))
	binary.NativeEndian.PutUint16(b[4:], kind)
	binary.NativeEndian.PutUint16(b[6:], flags)
	b = append(b, payload...)
	return append(b, make([]byte, (4-len(payload)%4)%4)...)
}

func attribute(kind uint16, value []byte) []byte {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint16(b, uint16(4+len(value)))
	binary.NativeEndian.PutUint16(b[2:], kind)
	b = append(b, value...)
	return append(b, make([]byte, (4-len(value)%4)%4)...)
}

func packed(a string) []byte { return netip.MustParseAddr(a).AsSlice() }

func index(i int32) []byte { return binary.NativeEndian.AppendUint32(nil, uint32(i)) }

// The interfaces of the tests, by index: a LAN, a VPN's tunnel and loopback
const (
	lan = 2
	vpn = 5
	lo  = 1
)

func interfaces(more map[int32]Link) map[int32]Link {
	out := map[int32]Link{lo: {"lo", 0x8 | 0x1, ""}, lan: {"lan0", 0x2 | 0x1 | 0x1000, ""}, vpn: {"tun0", 0x10 | 0x80 | 0x1 | 0x1000, ""},
		7: {"htc-ep0", 0x2 | 0x1, ""}, 8: {`wg"0`, 0x10 | 0x1, ""}}
	for i, l := range more {
		out[i] = l
	}
	return out
}

type spec struct {
	dst     string
	bits    byte
	gateway string
	scope   byte
	kind    byte
	hops    []hop
	oif     int32
	table   byte
}

// hop is a gateway, or none, through an interface.
type hop struct {
	gateway string
	index   int32
}

type opt func(*spec)

func dst(a string, bits byte) opt { return func(s *spec) { s.dst, s.bits = a, bits } }
func via(g string) opt            { return func(s *spec) { s.gateway = g } }
func scope(x byte) opt            { return func(s *spec) { s.scope = x } }
func kind(k byte) opt             { return func(s *spec) { s.kind = k } }
func oif(i int32) opt             { return func(s *spec) { s.oif = i } }
func multipath(hops ...hop) opt   { return func(s *spec) { s.hops = hops } }
func table(x byte) opt            { return func(s *spec) { s.table = x } }
func through(g string) hop        { return hop{g, lan} }

func route(opts ...opt) []byte {
	s := spec{kind: rtnUnicast, oif: lan, table: 254}
	for _, o := range opts {
		o(&s)
	}
	var attrs []byte
	if s.dst != "" {
		attrs = append(attrs, attribute(rtaDst, packed(s.dst))...)
	}
	if s.oif != 0 {
		attrs = append(attrs, attribute(rtaOif, index(s.oif))...)
	}
	if s.gateway != "" {
		attrs = append(attrs, attribute(rtaGateway, packed(s.gateway))...)
	}
	if len(s.hops) > 0 {
		var hops []byte
		for _, h := range s.hops {
			var inner []byte
			if h.gateway != "" {
				inner = attribute(rtaGateway, packed(h.gateway))
			}
			b := binary.NativeEndian.AppendUint16(nil, uint16(8+len(inner)))
			b = append(b, 0, 0)
			b = append(append(b, index(h.index)...), inner...)
			hops = append(hops, b...)
		}
		attrs = append(attrs, attribute(rtaMultipath, hops)...)
	}
	return append([]byte{afInet, s.bits, 0, 0, s.table, 3, s.scope, s.kind, 0, 0, 0, 0}, attrs...)
}

// state is NetworkState of routes, where the kernel chooses as kernelChooses
// says.
func state(routes []Route, links map[int32]Link, farEnds []netip.Addr) Network {
	ways, err := Ways(kernelChooses(routes))
	if err != nil {
		panic(err)
	}
	return NetworkState(routes, ways, links, farEnds)
}

// kernelChooses is the Toward of a kernel with no policy rules but the local
// and main tables': for an address, the route of the first of them with the
// longest prefix that holds it.
func kernelChooses(routes []Route) Toward {
	return func(a netip.Addr) ([]Route, error) {
		for _, t := range []uint32{255, 254} {
			best := -1
			for i, r := range routes {
				if r.Table == t && r.Destination.Contains(a) && (best < 0 || r.Destination.Bits() > routes[best].Destination.Bits()) {
					best = i
				}
			}
			if best >= 0 {
				return []Route{routes[best]}, nil
			}
		}
		return nil, nil
	}
}

func parse(t *testing.T, payloads ...[]byte) []Route {
	t.Helper()
	var out []Route
	for _, p := range payloads {
		r, err := ParseRoute(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func texts[T interface{ String() string }](xs []T) []string {
	out := []string{}
	for _, x := range xs {
		out = append(out, x.String())
	}
	return out
}

func addrs(xs ...string) []netip.Addr {
	var out []netip.Addr
	for _, x := range xs {
		out = append(out, netip.MustParseAddr(x))
	}
	return out
}

func equal[T comparable](t *testing.T, got, want []T, what ...any) {
	t.Helper()
	if !slices.Equal(got, want) && (len(got) != 0 || len(want) != 0) {
		t.Errorf("%v: got %v, want %v", what, got, want)
	}
}

func TestADefaultRouteThroughAGateway(t *testing.T) {
	r := parse(t, route(via("203.0.113.254")))[0]
	if r.Destination.String() != "0.0.0.0/0" || r.Kind != 1 || r.Scope != 0 ||
		!slices.Equal(r.Hops, []Hop{{lan, netip.MustParseAddr("203.0.113.254")}}) {
		t.Errorf("%+v", r)
	}
}

func TestANetworkTheMachineIsOn(t *testing.T) {
	r := parse(t, route(dst("203.0.113.0", 24), scope(rtScopeLink)))[0]
	if r.Destination.String() != "203.0.113.0/24" || r.Scope != rtScopeLink || !slices.Equal(r.Hops, []Hop{{lan, netip.Addr{}}}) ||
		len(r.Gateways()) != 0 {
		t.Errorf("%+v", r)
	}
}

func TestEveryGatewayOfARouteWithSeveral(t *testing.T) {
	r := parse(t, route(dst("128.104.0.0", 15), multipath(through("203.0.113.252"), hop{"10.8.0.1", vpn}, hop{"", lan}), oif(0)))[0]
	equal(t, texts(r.Gateways()), []string{"203.0.113.252", "10.8.0.1"})
	var indexes []int32
	for _, h := range r.Hops {
		indexes = append(indexes, h.Index)
	}
	equal(t, indexes, []int32{lan, vpn, lan}, "each hop keeps its interface")
}

func TestTheStateOfTheNetwork(t *testing.T) {
	found := parse(t, route(via("203.0.113.254")), route(dst("203.0.113.0", 24), scope(rtScopeLink)),
		route(dst("198.51.100.7", 32), scope(rtScopeLink)), route(dst("128.104.0.0", 15), via("203.0.113.253")),
		route(dst("203.0.113.1", 32), scope(254), kind(2))) // the machine's own address, in table local
	n := state(found, interfaces(nil), nil)
	equal(t, texts(n.Gateways), []string{"203.0.113.254"}, "only the default route leads out")
	equal(t, texts(n.RefusedGateways), []string{"203.0.113.253", "203.0.113.254"})
	equal(t, texts(n.Local), []string{"198.51.100.7/32", "203.0.113.0/24"})
	if n.BareDefault || len(n.Tunnels) != 0 || len(n.Tunnelled) != 0 {
		t.Errorf("tun0 has no route: %+v", n)
	}
	if !state(parse(t, route(scope(rtScopeLink))), interfaces(nil), nil).BareDefault {
		t.Error("a default route without a gateway")
	}
}

func TestAVPNsRoutes(t *testing.T) {
	// As a split-tunnel VPN sets them up: public networks and hosts through
	// its tunnel, with no gateway, the private ones it reaches, and one
	// through a gateway in it.
	l := scope(rtScopeLink)
	found := parse(t, route(via("192.168.86.1")), route(dst("192.168.86.0", 24), l),
		route(dst("128.105.82.0", 23), l, oif(vpn)), route(dst("3.22.113.166", 32), l, oif(vpn)),
		route(dst("10.0.0.0", 8), l, oif(vpn)), route(dst("128.104.0.0", 16), via("10.8.0.1"), oif(vpn)),
		route(dst("128.105.82.1", 32), l, oif(vpn)))
	n := state(found, interfaces(nil), addrs("128.105.82.1"))
	equal(t, texts(n.Gateways), []string{"192.168.86.1"}, "a gateway through the tunnel does not count")
	equal(t, texts(n.RefusedGateways), []string{"10.8.0.1", "128.105.82.1", "192.168.86.1"})
	equal(t, texts(n.Local), []string{"192.168.86.0/24"})
	if n.BareDefault {
		t.Error("bare default")
	}
	equal(t, n.Tunnels, []string{"tun0"})
	equal(t, texts(n.Tunnelled), []string{"3.22.113.166/32", "10.0.0.0/8", "128.104.0.0/16", "128.105.82.0/23"})
}

func TestADefaultRouteThroughATunnelIsNotUsed(t *testing.T) {
	for _, r := range [][]byte{route(scope(rtScopeLink), oif(vpn)), route(via("10.8.0.1"), oif(vpn))} {
		n := state(parse(t, r), interfaces(nil), nil)
		if !n.BareDefault || len(n.Gateways) != 0 {
			t.Errorf("%+v", n)
		}
	}
}

func TestAGatewayAlsoReachedThroughATunnelDoesNotCount(t *testing.T) {
	found := parse(t, route(via("10.8.0.1")), route(dst("128.104.0.0", 16), via("10.8.0.1"), oif(vpn)))
	if n := state(found, interfaces(nil), nil); len(n.Gateways) != 0 {
		t.Errorf("%v", n.Gateways)
	}
}

func TestARouteThroughAKnownInterfaceThatIsNotPointToPointIsLocal(t *testing.T) {
	for _, i := range []int32{lan, 7, lo} {
		r := parse(t, route(dst("198.51.100.0", 24), scope(rtScopeLink), oif(i)))
		equal(t, texts(state(r, interfaces(nil), nil).Local), []string{"198.51.100.0/24"}, i)
	}
}

func TestAnInterfaceThatIsUnknownOrUnnamedIsATunnel(t *testing.T) {
	// 0: a route over a nexthop object, which names no interface; 9: one not
	// listed
	for _, i := range []int32{0, 9} {
		found := parse(t, route(via("203.0.113.254")), route(dst("198.51.100.0", 24), scope(rtScopeLink), oif(i)),
			route(dst("128.104.0.0", 16), via("203.0.113.253"), oif(i)), route(via("203.0.113.252"), oif(i)))
		n := state(found, interfaces(nil), nil)
		equal(t, texts(n.Gateways), []string{"203.0.113.254"}, i)
		equal(t, texts(n.Tunnelled), []string{"0.0.0.0/0", "128.104.0.0/16", "198.51.100.0/24"}, i)
		if len(n.Local) != 0 || len(n.Tunnels) != 0 || !n.BareDefault {
			t.Errorf("%d: %+v", i, n)
		}
	}
	// A route over a nexthop object, as the kernel gives it without
	// nexthop_compat_mode
	nh := append([]byte{afInet, 16, 0, 0, 254, 3, 0, 1, 0, 0, 0, 0}, attribute(rtaDst, packed("128.104.0.0"))...)
	nh = append(nh, attribute(30, binary.NativeEndian.AppendUint32(nil, 7))...)
	if r := parse(t, nh)[0]; !slices.Equal(r.Hops, []Hop{{0, netip.Addr{}}}) {
		t.Errorf("%+v", r.Hops)
	}
}

func TestAMultipathRouteWithAHopThroughATunnel(t *testing.T) {
	found := parse(t, route(via("192.168.86.1")),
		route(dst("128.104.0.0", 16), multipath(through("192.168.86.1"), hop{"10.8.0.1", vpn}), oif(0)))
	n := state(found, interfaces(nil), nil)
	equal(t, texts(n.Gateways), []string{"192.168.86.1"})
	equal(t, texts(n.RefusedGateways), []string{"10.8.0.1", "192.168.86.1"})
	equal(t, texts(n.Tunnelled), []string{"128.104.0.0/16"})
	equal(t, texts(n.Multipath), []string{"128.104.0.0/16"})
	equal(t, n.Tunnels, []string{"tun0"})
	if n.BareDefault {
		t.Error("bare default")
	}
	// Through the LAN alone, it is an ordinary route, and as a default
	// route, both of its gateways lead out.
	n = state(parse(t, route(dst("128.104.0.0", 16), multipath(through("192.168.86.1"), through("192.168.86.2")), oif(0))),
		interfaces(nil), nil)
	if len(n.Gateways) != 0 || len(n.Tunnelled) != 0 || len(n.Multipath) != 0 {
		t.Errorf("%+v", n)
	}
	n = state(parse(t, route(multipath(through("192.168.86.1"), through("192.168.86.2")), oif(0))), interfaces(nil), nil)
	equal(t, texts(n.Gateways), []string{"192.168.86.1", "192.168.86.2"})
}

func TestAMultipathDefaultWithAHopThroughATunnel(t *testing.T) {
	n := state(parse(t, route(multipath(through("192.168.86.1"), hop{"10.8.0.1", vpn}), oif(0))), interfaces(nil), nil)
	if !n.BareDefault {
		t.Error("not bare")
	}
	equal(t, texts(n.Multipath), []string{"0.0.0.0/0"})
	equal(t, texts(n.Gateways), []string{"192.168.86.1"})
}

func TestAFarEndIsNeverAGateway(t *testing.T) {
	// The window before a route through the far end is added, and a tunnel
	// used only by a multipath route
	n := state(parse(t, route(via("192.168.86.1"))), interfaces(nil), addrs("128.105.82.1"))
	equal(t, texts(n.Gateways), []string{"192.168.86.1"})
	if !slices.Contains(n.RefusedGateways, netip.MustParseAddr("128.105.82.1")) {
		t.Error("the far end is not refused")
	}
	n = state(parse(t, route(via("128.105.82.1"))), interfaces(nil), addrs("128.105.82.1"))
	if len(n.Gateways) != 0 {
		t.Error("not even through the LAN")
	}
}

func TestWhichInterfacesAreTunnels(t *testing.T) {
	links := interfaces(map[int32]Link{10: {"wg0", 0x10 | 0x8, ""}, 11: {"ppp0", 0x10, ""}, 12: {"tap0", 0x1043, "tun"},
		13: {"ztabcdef", 0x1043, "tun"}, 14: {"wg1", 0x91, "wireguard"}, 15: {"vx0", 0x1043, "vxlan"}, 16: {"br0", 0x1043, "bridge"},
		17: {"eth0", 0x1043, "veth"}, 18: {"bond0", 0x1043, "bond"}, 19: {"eth0.5", 0x1043, "vlan"}, 20: {"gretap0", 0x1043, "gretap"},
		21: {"x0", 0x1043, "a kind not known"}})
	for i, want := range map[int32]bool{lan: false, lo: false, 7: false, 10: false, 16: false, 17: false, 18: false, 19: false,
		vpn: true, 8: true, 11: true, 12: true, 13: true, 14: true, 15: true, 20: true, 21: true, 99: true} {
		if Tunnel(links, i) != want {
			t.Errorf("%d %+v: %v", i, links[i], !want)
		}
	}
}

func TestAVPNOnATapInterfaceIsNoWayOut(t *testing.T) {
	// OpenVPN on a tap interface, which is not point-to-point, with a
	// gateway of its own, beside the LAN's default route
	links := interfaces(map[int32]Link{12: {"tap0", 0x1043, "tun"}})
	found := parse(t, route(dst("0.0.0.0", 1), via("10.8.0.1"), oif(12)), route(dst("128.0.0.0", 1), via("10.8.0.1"), oif(12)),
		route(dst("10.8.0.0", 24), scope(rtScopeLink), oif(12)), route(via("192.168.1.1")), route(dst("192.168.1.0", 24), scope(rtScopeLink)))
	n := state(found, links, nil)
	if len(n.Nexthops) != 0 {
		t.Error(n.Nexthops)
	}
	equal(t, texts(n.Tunnelled), []string{"0.0.0.0/1", "10.8.0.0/24", "128.0.0.0/1"})
	equal(t, n.Tunnels, []string{"tap0"})
	equal(t, texts(n.Local), []string{"192.168.1.0/24"})
	// As a default route of its own, ahead of the LAN's
	n = state(parse(t, route(via("10.8.0.1"), oif(12)), route(via("192.168.1.1"))), links, nil)
	if !n.BareDefault || len(n.Nexthops) != 0 {
		t.Errorf("%+v", n)
	}
	// One whose interface cannot be told from hardware is taken for it.
	links[12] = Link{"tap0", 0x1043, ""}
	n = state(found, links, nil)
	if !slices.Equal(n.Nexthops, []Nexthop{{"tap0", netip.MustParseAddr("10.8.0.1")}}) {
		t.Error(n.Nexthops)
	}
}

func TestOnlyTheRoutesTheKernelChoosesLeadOut(t *testing.T) {
	// Without policy rules, of the main table's routes, a default route of
	// another table and other routes' gateways do not lead out.
	found := parse(t, route(via("192.168.1.1")), route(via("192.168.1.2"), table(100)), route(via("192.168.1.3"), kind(6), table(101)),
		route(dst("128.104.0.0", 16), via("192.168.1.4")))
	n := state(found, interfaces(nil), nil)
	equal(t, texts(n.Gateways), []string{"192.168.1.1"})
	equal(t, texts(n.RefusedGateways), []string{"192.168.1.1", "192.168.1.2", "192.168.1.3", "192.168.1.4"})
	// A table above 255 is in RTA_TABLE.
	big := append(route(via("192.168.1.5"), table(252)), attribute(rtaTable, binary.NativeEndian.AppendUint32(nil, 1000))...)
	if r := parse(t, big)[0]; r.Table != 1000 {
		t.Error(r.Table)
	}
	links := interfaces(map[int32]Link{3: {"eth0", 0x1043, ""}, 10: {"wg0", 0x91, "wireguard"}, 12: {"tap0", 0x1043, "tun"}})
	for _, c := range []struct {
		name         string
		routes, ways [][]byte
		want         []string
	}{
		// Docker Desktop's VM: no default route in the main table; a policy
		// rule leads to table 2's
		{"a default route of another table", [][]byte{route(dst("192.168.65.0", 24), scope(rtScopeLink), oif(3)),
			route(via("192.168.65.1"), oif(3), table(2))}, [][]byte{route(via("192.168.65.1"), oif(3), table(2))}, []string{"192.168.65.1"}},
		// wg-quick: everything without its mark goes to table 51820, the
		// main table's default route is passed over
		{"wg-quick", [][]byte{route(via("192.168.1.1")), append(route(scope(rtScopeLink), oif(10), table(252)),
			attribute(rtaTable, binary.NativeEndian.AppendUint32(nil, 51820))...)},
			[][]byte{append(route(scope(rtScopeLink), oif(10), table(252)), attribute(rtaTable, binary.NativeEndian.AppendUint32(nil, 51820))...)}, nil},
		// NetworkManager's full-tunnel VPN, its default route ahead of the
		// LAN's
		{"a full tunnel", [][]byte{route(via("10.8.0.1"), oif(vpn)), route(via("192.168.1.1"))},
			[][]byte{route(via("10.8.0.1"), oif(vpn))}, nil},
		{"0.0.0.0/1 and 128.0.0.0/1", [][]byte{route(dst("0.0.0.0", 1), scope(rtScopeLink), oif(vpn)),
			route(dst("128.0.0.0", 1), scope(rtScopeLink), oif(vpn)), route(via("192.168.1.1"))},
			[][]byte{route(dst("0.0.0.0", 1), scope(rtScopeLink), oif(vpn)), route(dst("128.0.0.0", 1), scope(rtScopeLink), oif(vpn))}, nil},
		{"a tap VPN", [][]byte{route(via("10.8.0.1"), oif(12)), route(via("192.168.1.1"))}, [][]byte{route(via("10.8.0.1"), oif(12))}, nil},
		{"a route that refuses", [][]byte{route(via("192.168.1.1"))}, [][]byte{route(kind(6))}, nil},
	} {
		n := NetworkState(parse(t, c.routes...), parse(t, c.ways...), links, nil)
		equal(t, texts(n.Gateways), c.want, c.name)
	}
}

func TestTheBridgesAreAskedAbout(t *testing.T) {
	address := func(i int32, bits byte, a string) []byte {
		b := append([]byte{afInet, bits, 0, 0}, index(i)...)
		return append(b, attribute(ifaLocal, packed(a))...)
	}
	if i, p, ok := ParseAddress(address(9, 24, "172.30.0.1")); !ok || i != 9 || p.String() != "172.30.0.1/24" {
		t.Error(i, p, ok)
	}
	links := interfaces(map[int32]Link{9: {"chtc-jobs0", 0x1003, "bridge"}})
	answering(t, slices.Concat(message(rtmNewAddr, address(9, 24, "172.30.0.1"), 0), message(rtmNewAddr, address(7, 24, "172.31.0.2"), 0),
		message(rtmNewAddr, address(lan, 24, "203.0.113.1"), 0), message(rtmNewAddr, address(8, 32, "10.0.0.1"), 0), done()))
	sources, err := bridgeSources(links)
	if err != nil || !slices.Equal(sources, []source{{7, netip.MustParseAddr("172.31.0.1")}, {9, netip.MustParseAddr("172.30.0.2")}}) {
		t.Errorf("%v, %v", sources, err)
	}
	// Each probe from each bridge, as forwarded traffic
	sent := recording(t, message(rtmNewRoute, route(via("10.255.77.2"), table(77)), 0))
	ways, err := routesTo(nets.Probes4[0], sources)
	if err != nil || len(ways) != 1 || ways[0].Table != 77 {
		t.Errorf("%+v, %v", ways, err)
	}
	if len(*sent) != 2 || !slices.Equal((*sent)[1][16:], nets.ForwardQuery(nets.Probes4[0], netip.MustParseAddr("172.30.0.2"), 9)) {
		t.Errorf("%v", *sent)
	}
	// Without a bridge, as this machine's own traffic
	*sent = nil
	if _, err := routesTo(nets.Probes4[0], nil); err != nil || len(*sent) != 1 || !slices.Equal((*sent)[0][16:], nets.RouteQuery(nets.Probes4[0])) {
		t.Errorf("%v, %v", *sent, err)
	}
}

// ownTraffic asks the kernel as for this machine's own traffic.
func ownTraffic(a netip.Addr) ([]Route, error) { return routesTo(a, nil) }

func TestTheRoutesTheKernelChooses(t *testing.T) {
	answer := message(rtmNewRoute, route(via("192.168.65.1"), table(2)), 0)
	answering(t, answer)
	ways, err := Ways(ownTraffic)
	if err != nil || len(ways) != 1 || ways[0].Table != 2 || !slices.Equal(texts(ways[0].Gateways()), []string{"192.168.65.1"}) {
		t.Errorf("%+v, %v", ways, err)
	}
	// No route, or one that refuses
	for _, code := range []syscall.Errno{syscall.ENETUNREACH, syscall.EACCES, syscall.EINVAL} {
		answering(t, message(nlmsgError, binary.NativeEndian.AppendUint32(nil, uint32(-int32(code))), 0)) // #nosec G115 -- an errno
		if ways, err := Ways(ownTraffic); err != nil || len(ways) != 0 {
			t.Errorf("%v: %+v, %v", code, ways, err)
		}
	}
	answering(t, message(nlmsgError, binary.NativeEndian.AppendUint32(nil, uint32(0x100000000-1)), 0))
	if _, err := Ways(ownTraffic); !errors.Is(err, syscall.EPERM) {
		t.Error(err)
	}
}

// fake answers every read with the same bytes, and keeps what is sent if
// sent is not nil.
type fake struct {
	answer []byte
	sent   *[][]byte
}

func (f fake) Send(b []byte) error {
	if f.sent != nil {
		*f.sent = append(*f.sent, slices.Clone(b))
	}
	return nil
}
func (f fake) Recv(b []byte) (int, error) { return copy(b, f.answer), nil }
func (f fake) Close() error               { return nil }

func answering(t *testing.T, answer []byte) {
	t.Helper()
	before := dial
	dial = func() (conn, error) { return fake{answer: answer}, nil }
	t.Cleanup(func() { dial = before })
}

// recording is answering, and gives what is sent.
func recording(t *testing.T, answer []byte) *[][]byte {
	t.Helper()
	before := dial
	sent := &[][]byte{}
	dial = func() (conn, error) { return fake{answer, sent}, nil }
	t.Cleanup(func() { dial = before })
	return sent
}

func done() []byte { return message(nlmsgDone, make([]byte, 4), 0) }

func TestTheFarEndOfAPointToPointAddress(t *testing.T) {
	address := func(local, remote string) []byte {
		b := append([]byte{afInet, 32, 0, 0}, index(vpn)...)
		b = append(b, attribute(ifaAddress, packed(remote))...)
		return append(b, attribute(ifaLocal, packed(local))...)
	}
	if a, ok := ParsePeer(address("10.99.0.1", "128.105.82.1")); !ok || a.String() != "128.105.82.1" {
		t.Error(a, ok)
	}
	if _, ok := ParsePeer(address("203.0.113.1", "203.0.113.1")); ok {
		t.Error("an address that is its own far end")
	}
	answering(t, slices.Concat(message(rtmNewAddr, address("10.99.0.1", "128.105.82.1"), 0),
		message(rtmNewAddr, address("203.0.113.1", "203.0.113.1"), 0), done()))
	peers, err := Peers()
	if err != nil {
		t.Fatal(err)
	}
	equal(t, texts(peers), []string{"128.105.82.1"})
}

func TestAnInterface(t *testing.T) {
	payload := []byte{0, 0, 0xfe, 0xff}
	payload = append(payload, index(vpn)...)
	payload = binary.NativeEndian.AppendUint32(payload, 0x10|0x1)
	payload = append(payload, 0, 0, 0, 0)
	payload = append(payload, attribute(iflaIfname, []byte("tun0\x00"))...)
	if i, l := ParseLink(payload); i != vpn || l != (Link{"tun0", 0x11, ""}) {
		t.Error(i, l)
	}
	info := attribute(iflaLinkinfo|0x8000, slices.Concat(attribute(iflaInfoKind, []byte("tun\x00")), attribute(2, []byte{1, 2, 3, 4})))
	if _, l := ParseLink(append(payload, info...)); l != (Link{"tun0", 0x11, "tun"}) {
		t.Error(l)
	}
}

func TestADumpKeepsOnlyTheFamilyAskedFor(t *testing.T) {
	// A kernel without IPv6 answers a request for IPv6 routes with every
	// family's.
	v4 := route(via("203.0.113.254"))
	v6 := append([]byte{10, 0, 0, 0, 254, 3, 0, 1, 0, 0, 0, 0}, attribute(rtaGateway, packed("2001:db8::1"))...)
	answering(t, slices.Concat(message(rtmNewRoute, v4, 0), message(rtmNewRoute, v6, 0), done()))
	gateways := func(family byte) []string {
		routes, err := routesOf(family)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range routes {
			out = append(out, texts(r.Gateways())...)
		}
		return out
	}
	equal(t, gateways(10), []string{"2001:db8::1"})
	equal(t, gateways(afInet), []string{"203.0.113.254"})
}

func TestADumpOfTheInterfaces(t *testing.T) {
	payload := append([]byte{0, 0, 1, 0}, index(lan)...)
	payload = binary.NativeEndian.AppendUint32(payload, 0x1003)
	payload = append(payload, 0, 0, 0, 0)
	answering(t, slices.Concat(message(rtmNewLink, append(payload, attribute(iflaIfname, []byte("lan0\x00"))...), 0), done()))
	links, err := Links()
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links[lan] != (Link{"lan0", 0x1003, ""}) {
		t.Error(links)
	}
}

func TestADumpThatKeepsChanging(t *testing.T) {
	answering(t, slices.Concat(message(rtmNewLink, make([]byte, 16), nlmFDumpIntr), done()))
	if _, err := Links(); err == nil || err.Error() != "the interfaces kept changing while they were listed" {
		t.Error(err)
	}
	answering(t, message(nlmsgError, binary.NativeEndian.AppendUint32(nil, uint32(0x100000000-1)), 0))
	if _, err := Links(); err == nil || !errors.Is(err, syscall.EPERM) {
		t.Error(err)
	}
}

func TestMessagesThatAreCutShortAreNotReadPast(t *testing.T) {
	whole := message(rtmNewRoute, route(via("203.0.113.254")), 0)
	if n := len(Messages(whole)); n != 1 {
		t.Error(n)
	}
	if n := len(Messages(whole[:len(whole)-3])); n != 0 {
		t.Error(n)
	}
}

// settings writes the network file and the name servers' for a test.
func settings(t *testing.T, conf map[string]string, resolvers ...string) {
	t.Helper()
	dir := t.TempDir()
	var b strings.Builder
	for k, v := range conf {
		b.WriteString(k + "=" + v + "\n")
	}
	var r strings.Builder
	for _, a := range resolvers {
		r.WriteString("nameserver " + a + "\n")
	}
	before, beforeResolv, beforeWindows := Conf, ResolvConfs, Windows
	Conf, ResolvConfs = filepath.Join(dir, "network"), []string{filepath.Join(dir, "none"), filepath.Join(dir, "none2"), filepath.Join(dir, "resolv.conf")}
	Windows = filepath.Join(dir, "htc-wsl")
	t.Cleanup(func() { Conf, ResolvConfs, Windows = before, beforeResolv, beforeWindows })
	for path, text := range map[string]string{Conf: b.String(), ResolvConfs[2]: r.String()} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

type rulesCase struct {
	pool    []netip.Addr
	broker  Broker
	found   [][]byte
	farEnds []string
	links   map[int32]Link
	conf    map[string]string
	// resolvers are the name servers, 203.0.113.53 if there are none
	resolvers []string
	// noDefault leaves out the LAN's default route
	noDefault bool
}

func (c rulesCase) state(t *testing.T) (*State, []string, error) {
	t.Helper()
	resolvers := c.resolvers
	if resolvers == nil {
		resolvers = []string{"203.0.113.53"}
	}
	settings(t, c.conf, resolvers...)
	pool := c.pool
	if pool == nil {
		pool = addrs("203.0.113.50")
	}
	found := append([][]byte{route(dst("203.0.113.0", 24), scope(253))}, c.found...)
	if !c.noDefault {
		found = append(found, route(via("203.0.113.254")))
	}
	routes := parse(t, found...)
	s, err := NewState(pool, routes, kernelChooses(routes), interfaces(c.links), c.broker, addrs(c.farEnds...), nil)
	if err != nil {
		return nil, nil, err
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSuffix(Rules(s, Comment), "\n"), "\n") {
		lines = append(lines, strings.TrimSpace(l))
	}
	return s, lines, nil
}

func rules(t *testing.T, c rulesCase) (*State, []string) {
	t.Helper()
	s, lines, err := c.state(t)
	if err != nil {
		t.Fatal(err)
	}
	return s, lines
}

func chain(lines []string) []string { return lines[slices.Index(lines, "chain from_container {"):] }

// beforeRefusal checks that a line comes before the refusal of the
// blocked addresses.
func beforeRefusal(t *testing.T, lines []string, first string) {
	t.Helper()
	i, j := slices.Index(lines, first), slices.Index(lines, refuse)
	if i < 0 || j < 0 || i >= j {
		t.Errorf("%q is not before %q", first, refuse)
	}
}

const refuse = "ip daddr @blocked reject with icmp admin-prohibited"

func TestTheExceptionsComeBeforeWhatIsRefused(t *testing.T) {
	_, lines := rules(t, rulesCase{conf: map[string]string{"ALLOW_NETS": "10.1.2.0/24"}})
	c := chain(lines)
	var order []int
	for _, text := range []string{"ct state established", "fib daddr type", "meta l4proto { tcp, udp } th dport 53 ip daddr . oifname . rt ip nexthop @resolvers accept",
		`iifname { "htc-ep0", "chtc-ep0" } ip daddr { 203.0.113.50 } tcp dport 9618 accept`,
		"ip daddr { 10.1.2.0/24 } accept", "ip daddr @blocked reject", "oifname . ip daddr @gateways reject",
		"tcp dport 25 reject", "oifname . rt ip nexthop @gateways accept", "reject with icmpx admin-prohibited"} {
		order = append(order, slices.IndexFunc(c, func(l string) bool { return strings.HasPrefix(l, text) }))
	}
	if !slices.IsSorted(order) || slices.Contains(order, -1) {
		t.Error(order)
	}
	if c[order[len(order)-1]+1] != "}" {
		t.Error("nothing gets past the last reject")
	}
}

func TestNameServersAreReachedOnlyOutOfAWayOut(t *testing.T) {
	// One on the LAN, one that is the gateway, one through a VPN's tunnel,
	// one on the internet, one that this machine is, and one that a route of
	// its own leads to through another interface
	l := scope(rtScopeLink)
	vpnRoutes := [][]byte{route(dst("10.0.0.0", 8), l, oif(vpn))}
	found := append(slices.Clone(vpnRoutes), route(dst("203.0.113.1", 32), table(255), kind(rtnLocal), scope(254)),
		route(dst("192.168.65.7", 32), l, oif(11)))
	s, lines := rules(t, rulesCase{found: found, links: map[int32]Link{11: {"services1", 0x2 | 0x1, "veth"}},
		resolvers: []string{"203.0.113.53", "203.0.113.254", "10.8.0.53", "9.9.9.9", "203.0.113.1", "192.168.65.7"}})
	want := `elements = { 9.9.9.9 . "lan0" . 203.0.113.254, 192.168.65.7 . "services1" . 192.168.65.7, ` +
		`203.0.113.53 . "lan0" . 203.0.113.53, 203.0.113.254 . "lan0" . 203.0.113.254 }`
	if !slices.Contains(lines, want) {
		t.Error(lines)
	}
	local := `iifname { "htc-ep0", "chtc-ep0", "chtc-jobs0" } ip daddr { 203.0.113.1 } meta l4proto { tcp, udp } th dport 53 accept`
	if i := slices.Index(lines, local); i < 0 || lines[i+1] != `iifname { "htc-ep0", "chtc-ep0", "chtc-jobs0" } reject` {
		t.Error("a name server that is this machine itself")
	}
	for _, l := range lines {
		if strings.Contains(l, "10.8.0.53") {
			t.Error("a name server through the tunnel:", l)
		}
	}
	equal(t, texts(s.NameServers()), []string{"9.9.9.9", "192.168.65.7", "203.0.113.1", "203.0.113.53", "203.0.113.254"})
	// Without a way out, as with a VPN that takes all traffic, no name
	// server is reached.
	_, lines = rules(t, rulesCase{found: [][]byte{vpnRoutes[0], route(l, oif(vpn))}, noDefault: true, resolvers: []string{"203.0.113.53", "10.8.0.53"}})
	text := strings.Join(lines, "\n")
	if strings.Contains(text, " . \"") || strings.Contains(text, "dport 53 accept") {
		t.Error(text)
	}
}

func TestTheNameServersAreReadFromTheFirstFileThatCanBe(t *testing.T) {
	settings(t, nil, "203.0.113.53")
	equal(t, texts(Resolvers()), []string{"203.0.113.53"})
	for i, text := range map[int]string{1: "nameserver 10.8.0.53\n", 0: "nameserver 192.168.1.1\nnameserver 127.0.0.53\n"} {
		if err := os.WriteFile(ResolvConfs[i], []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	equal(t, texts(Resolvers()), []string{"192.168.1.1"}, "the agent's copy")
	// An empty copy is the agent's word that there are none.
	if err := os.WriteFile(ResolvConfs[0], nil, 0o600); err != nil {
		t.Fatal(err)
	}
	equal(t, texts(Resolvers()), nil, "none")
}

func TestTheGatewaysAreTheOnlyListOfThisMachinesNetworks(t *testing.T) {
	s, lines := rules(t, rulesCase{})
	if !slices.Contains(lines, `elements = { "lan0" . 203.0.113.254 }`) {
		t.Error(lines)
	}
	if strings.Contains(strings.Join(lines, "\n"), "203.0.113.0/24") {
		t.Error("the LAN is in the rules")
	}
	blocked := strings.Split(s.Blocked(), ",")
	for _, n := range []string{"203.0.113.0/24", "203.0.113.254/32"} {
		if !slices.Contains(blocked, n) {
			t.Error(n)
		}
	}
}

func TestNothingLeavesThroughAVPNButTheExceptions(t *testing.T) {
	l := scope(rtScopeLink)
	s, lines := rules(t, rulesCase{found: [][]byte{route(dst("128.105.82.0", 23), l, oif(vpn)), route(dst("10.0.0.0", 8), l, oif(vpn)),
		route(dst("172.20.0.0", 16), via("10.8.0.1"), oif(vpn))}, farEnds: []string{"128.105.82.1"},
		broker: Broker{Port: 443, Addresses: addrs("128.105.82.217")}, conf: map[string]string{"ALLOW_NETS": "128.105.83.0/24"}})
	if !slices.Contains(lines, `elements = { "lan0" . 203.0.113.254 }`) {
		t.Error("gateways through the tunnel do not lead out")
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "oifname") && strings.Contains(l, "accept") && !strings.Contains(l, "@gateways") {
			t.Error(l)
		}
	}
	blocked := strings.Split(s.Blocked(), ",")
	for _, n := range []string{"128.105.82.0/23", "128.105.82.1/32", "10.8.0.1/32", "172.20.0.0/16", "203.0.113.0/24", "10.0.0.0/8"} {
		if !slices.Contains(blocked, n) {
			t.Error(n)
		}
	}
	c := chain(lines)
	for _, e := range []string{`iifname { "htc-ep0", "chtc-ep0" } ip daddr { 128.105.82.217 } tcp dport 443 accept`,
		`iifname { "htc-ep0", "chtc-ep0" } ip daddr { 203.0.113.50 } tcp dport 9618 accept`, "ip daddr { 128.105.83.0/24 } accept"} {
		beforeRefusal(t, c, e)
	}
	if c[slices.Index(c, "oifname . rt ip nexthop @gateways accept")+1] != "reject with icmpx admin-prohibited" {
		t.Error("the last reject")
	}
}

func TestAPointToPointInterfaceWithoutRoutesChangesNothing(t *testing.T) {
	s0, _ := rules(t, rulesCase{})
	ccb := map[int32]Link{12: {"ccb0", 0x10 | 0x1, ""}}
	s1, _ := rules(t, rulesCase{links: ccb})
	if !s0.Equal(s1) || len(s1.Tunnels) != 0 {
		t.Error("a point-to-point interface without routes")
	}
	// Nor does one whose only route is to its far end
	s, lines := rules(t, rulesCase{links: ccb, found: [][]byte{route(dst("10.77.0.2", 32), scope(rtScopeLink), oif(12))},
		farEnds: []string{"10.77.0.2"}})
	if len(s.Tunnels) != 0 || !slices.Contains(lines, `elements = { "lan0" . 203.0.113.254 }`) {
		t.Error("its far end is no gateway")
	}
}

func TestAGatewayIsMatchedWithItsInterface(t *testing.T) {
	_, lines := rules(t, rulesCase{links: map[int32]Link{13: {"eth1", 0x2 | 0x1, ""}}, noDefault: true,
		found: [][]byte{route(multipath(hop{"203.0.113.253", 13}, hop{"203.0.113.254", 13}, through("203.0.113.254")), oif(0))}})
	for _, l := range []string{`elements = { "eth1" . 203.0.113.253, "eth1" . 203.0.113.254, "lan0" . 203.0.113.254 }`,
		"oifname . rt ip nexthop @gateways accept", "oifname . ip daddr @gateways reject with icmp admin-prohibited"} {
		if !slices.Contains(lines, l) {
			t.Error(l)
		}
	}
	// A name the rules may not hold is left out, so its gateway is no way out.
	s, _ := rules(t, rulesCase{links: map[int32]Link{12: {`e "x`, 0x2 | 0x1, ""}}, found: [][]byte{route(via("203.0.113.253"), oif(12))}})
	if len(s.Nexthops) != 0 {
		t.Error(s.Nexthops)
	}
}

func TestANetworkSpreadOverATunnelAndTheLANIsRefusedOutright(t *testing.T) {
	s, lines := rules(t, rulesCase{found: [][]byte{route(dst("128.104.0.0", 16), multipath(through("203.0.113.254"), hop{"10.8.0.1", vpn}), oif(0))},
		pool: addrs("128.104.5.5"), broker: Broker{Port: 443, Addresses: addrs("128.104.6.6")}})
	if !slices.Contains(lines, `elements = { "lan0" . 203.0.113.254 }`) {
		t.Error("gateways")
	}
	blocked := lines[slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "elements = { 0.0.0.0/8") })]
	if !strings.Contains(blocked, "128.104.0.0/16") || !slices.Contains(strings.Split(s.Blocked(), ","), "128.104.0.0/16") {
		t.Error(blocked)
	}
	c := chain(lines)
	for _, e := range []string{`iifname { "htc-ep0", "chtc-ep0" } ip daddr { 128.104.5.5 } tcp dport 9618 accept`,
		`iifname { "htc-ep0", "chtc-ep0" } ip daddr { 128.104.6.6 } tcp dport 443 accept`} {
		beforeRefusal(t, c, e)
	}
}

func TestThePoolIsReachedInABlockedRange(t *testing.T) {
	_, lines := rules(t, rulesCase{pool: addrs("10.0.0.5")})
	beforeRefusal(t, chain(lines), `iifname { "htc-ep0", "chtc-ep0" } ip daddr { 10.0.0.5 } tcp dport 9618 accept`)
}

func TestThePoolIsNoExceptionWhenHTCondorGoesThroughTheBroker(t *testing.T) {
	for _, c := range []struct{ outbound, want string }{{"", "cm.example.org"}, {"false", "cm.example.org"}, {"true", ""}} {
		settings(t, map[string]string{"POOL": "cm.example.org", "OUTBOUND_CCB": c.outbound})
		if got := PoolName(); got != c.want {
			t.Errorf("%q: %q", c.outbound, got)
		}
	}
	if len(Lookup("")) != 0 {
		t.Error("lookup of nothing")
	}
	_, lines := rules(t, rulesCase{pool: []netip.Addr{}, conf: map[string]string{"OUTBOUND_CCB": "true"}})
	for _, l := range lines {
		if strings.Contains(l, "9618") {
			t.Error(l)
		}
	}
}

const accessPoints = `iifname { "htc-ep0", "chtc-ep0" } oifname { "lan0" } ip daddr != @not_access_points tcp dport 9618 accept`

// forJobs are the lines of the chain that jobs' traffic passes through, with
// those that name only the execution point's bridges left out.
func forJobs(lines []string) []string {
	var out []string
	for _, l := range chain(lines) {
		if !strings.HasPrefix(l, `iifname { "htc-ep0", "chtc-ep0" } `) {
			out = append(out, l)
		}
	}
	return out
}

// notAccessPoints is the not_access_points set's elements as the rules
// give them.
func notAccessPoints(t *testing.T, lines []string) []string {
	t.Helper()
	i := slices.Index(lines, "set not_access_points {")
	if i < 0 || !strings.HasPrefix(lines[i+4], "elements = { ") {
		t.Fatal(lines)
	}
	return strings.Split(strings.TrimSuffix(strings.TrimPrefix(lines[i+4], "elements = { "), " }"), ", ")
}

func TestAccessPointsOnTheLANAreReachedByHTCondorOnPort9618(t *testing.T) {
	_, lines := rules(t, rulesCase{})
	beforeRefusal(t, chain(lines), accessPoints)
	got := notAccessPoints(t, lines)
	// Not the LAN, nor the private ranges that a LAN may use
	for _, n := range []string{"203.0.113.0/24", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10"} {
		if slices.Contains(got, n) {
			t.Error(n)
		}
	}
	// The gateway, and the reserved ranges and the clouds' services
	for _, n := range []string{"203.0.113.254/32", "0.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "168.63.129.16/32", "224.0.0.0/4"} {
		if !slices.Contains(got, n) {
			t.Error(n)
		}
	}
}

func TestJobsAreRefusedTheLANAsBefore(t *testing.T) {
	// The same machine, with HTCondor going through the broker, has no
	// exception for the access points; what applies to the jobs is the same.
	for _, c := range []rulesCase{
		{},
		{conf: map[string]string{"ALLOW_NETS": "10.1.2.0/24", "BLOCK_NETS": "198.51.100.0/24"}},
		{found: [][]byte{route(dst("10.0.0.0", 8), scope(rtScopeLink), oif(vpn))}, farEnds: []string{"10.8.0.1"}},
	} {
		_, with := rules(t, c)
		if !slices.Contains(with, accessPoints) {
			t.Fatal(with)
		}
		conf := maps.Clone(c.conf)
		if conf == nil {
			conf = map[string]string{}
		}
		conf["OUTBOUND_CCB"] = "true"
		c.conf = conf
		_, without := rules(t, c)
		if slices.Contains(without, accessPoints) {
			t.Error("the exception through the broker")
		}
		equal(t, forJobs(with), forJobs(without))
		for _, l := range forJobs(with) {
			if strings.Contains(l, "not_access_points") || strings.Contains(l, "9618") {
				t.Error("for the jobs:", l)
			}
		}
	}
}

func TestAccessPointsAreNotReachedThroughATunnelNorInBlockedNetworks(t *testing.T) {
	l := scope(rtScopeLink)
	s, lines := rules(t, rulesCase{found: [][]byte{route(dst("198.51.100.0", 24), l, oif(vpn)),
		route(dst("192.0.2.0", 24), multipath(through("203.0.113.254"), hop{"10.8.0.1", vpn}), oif(0))},
		farEnds: []string{"10.8.0.1"}, conf: map[string]string{"BLOCK_NETS": "203.0.113.128/25"}})
	if !slices.Contains(lines, accessPoints) {
		t.Error("only the way out's interface:", lines)
	}
	got := notAccessPoints(t, lines)
	for _, n := range []string{"203.0.113.128/25", "192.0.2.0/24", "10.8.0.1/32", "203.0.113.254/32"} {
		if !slices.Contains(got, n) {
			t.Error(n)
		}
	}
	equal(t, texts(s.NotAccessPoints), got)
}

func TestWithoutAWayOutHTCondorReachesNoAccessPoint(t *testing.T) {
	_, lines := rules(t, rulesCase{found: [][]byte{route(scope(rtScopeLink), oif(vpn))}, noDefault: true})
	if strings.Contains(strings.Join(lines, "\n"), "@not_access_points tcp dport") {
		t.Error(lines)
	}
	closed := Rules(Closed(addrs("203.0.113.50")), Comment)
	if strings.Contains(closed, "@not_access_points tcp dport") {
		t.Error(closed)
	}
	var trimmed []string
	for _, l := range strings.Split(closed, "\n") {
		trimmed = append(trimmed, strings.TrimSpace(l))
	}
	equal(t, notAccessPoints(t, trimmed), texts(reserved), "the set of rules that let nothing out")
}

func TestALookupThatFailsKeepsTheLastAnswerForAWhile(t *testing.T) {
	beforeResolve, beforeClock := resolve, clock
	t.Cleanup(func() { resolve, clock = beforeResolve, beforeClock })
	now := time.Unix(1000, 0)
	clock = func() time.Time { return now }
	var answer []netip.Addr
	var err error
	resolve = func(context.Context, string) ([]netip.Addr, error) { return answer, err }
	answer = addrs("192.0.2.9", "::ffff:192.0.2.8", "192.0.2.9")
	equal(t, texts(Lookup("cm.example.org")), []string{"192.0.2.8", "192.0.2.9"})
	answer, err = nil, errors.New("timed out")
	now = now.Add(Remember - time.Second)
	equal(t, texts(Lookup("cm.example.org")), []string{"192.0.2.8", "192.0.2.9"}, "a failure")
	answer, err = nil, nil
	equal(t, texts(Lookup("cm.example.org")), []string{"192.0.2.8", "192.0.2.9"}, "no addresses")
	equal(t, texts(Lookup("other.example.org")), nil, "another name")
	now = now.Add(time.Second)
	equal(t, texts(Lookup("cm.example.org")), nil, "too long ago")
	// Each answer found starts the time again.
	answer = addrs("192.0.2.7")
	Lookup("cm.example.org")
	answer, err = nil, errors.New("timed out")
	now = now.Add(Remember - time.Second)
	equal(t, texts(Lookup("cm.example.org")), []string{"192.0.2.7"})
}

func TestTheBrokerIsReachedAtItsPublicAddressesOnly(t *testing.T) {
	broker := func(a string, port string) string {
		return `iifname { "htc-ep0", "chtc-ep0" } ip daddr { ` + a + ` } tcp dport ` + port + ` accept`
	}
	l := scope(rtScopeLink)
	refused := []string{"10.0.0.7", "192.168.86.9", "100.64.1.1", "198.18.0.5", "192.0.0.9", "240.0.0.1", "0.1.2.3",
		"203.0.113.9", "203.0.113.254", "10.8.0.1", "128.105.82.1", "26.7.8.9"}
	s, lines := rules(t, rulesCase{broker: Broker{Port: 443, Addresses: addrs(append([]string{"128.105.82.217"}, refused...)...)},
		farEnds: []string{"128.105.82.1"}, conf: map[string]string{"BLOCK_NETS": "26.0.0.0/8"},
		found: [][]byte{route(dst("128.105.82.0", 23), l, oif(vpn)), route(dst("172.20.0.0", 16), via("10.8.0.1"), oif(vpn))}})
	if !slices.Contains(lines, broker("128.105.82.217", "443")) {
		t.Error("a public address, through a tunnel")
	}
	equal(t, texts(s.Broker), []string{"128.105.82.217"})
	beforeRefusal(t, chain(lines), broker("128.105.82.217", "443"))
	// The owner's allowed networks are the exception.
	_, lines = rules(t, rulesCase{broker: Broker{Port: 8443, Addresses: addrs("10.0.0.7", "203.0.113.9")},
		conf: map[string]string{"ALLOW_NETS": "10.0.0.0/24"}})
	if !slices.Contains(lines, broker("10.0.0.7", "8443")) {
		t.Error("allowed")
	}
	_, lines = rules(t, rulesCase{broker: Broker{Port: 443, Addresses: addrs("203.0.113.9", "10.0.0.7")}})
	for _, l := range lines {
		if strings.Contains(l, "tcp dport 443") {
			t.Error("on the LAN or in a private range:", l)
		}
	}
	_, lines = rules(t, rulesCase{broker: Broker{Port: 0, Addresses: addrs("128.105.82.217")}})
	if strings.Contains(strings.Join(lines, "\n"), "128.105.82.217") {
		t.Error("no broker is set")
	}
}

func TestTheReservedRangesAndTheCloudsServicesAreRefused(t *testing.T) {
	_, lines := rules(t, rulesCase{})
	blocked := lines[slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "elements = { 0.0.0.0/8") })]
	for _, n := range []string{"0.0.0.0/8", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4", "10.0.0.0/8", "100.64.0.0/10",
		"169.254.0.0/16", "168.63.129.16/32"} {
		if !strings.Contains(blocked, n) {
			t.Error(n)
		}
	}
}

func TestTheBrokersNameAndPort(t *testing.T) {
	for _, c := range []struct {
		url  string
		host string
		port int
	}{{"wss://ccb.example.org/ccb/tunnel", "ccb.example.org", 443}, {"wss://ccb.example.org:8443/x", "ccb.example.org", 8443}, {"", "", 0}} {
		conf := map[string]string{}
		if c.url != "" {
			conf["BROKER"] = c.url
		}
		settings(t, conf)
		host, port, err := BrokerHost()
		if err != nil || host != c.host || port != c.port {
			t.Error(c.url, host, port, err)
		}
	}
	for _, url := range []string{"wss://ccb.example.org:99999/x", "wss:///x", "gopher://ccb.example.org/x"} {
		settings(t, map[string]string{"BROKER": url})
		if _, _, err := BrokerHost(); err == nil {
			t.Error(url)
		}
		if b := BrokerState(); b.Port != 0 || len(b.Addresses) != 0 || b.Error == "" {
			t.Error(url, b)
		}
	}
	settings(t, map[string]string{"BROKER": "wss:///x"})
	if b := BrokerState(); b.Error != "the broker wss:///x has no host or port" {
		t.Error(b.Error)
	}
	settings(t, map[string]string{"BROKER": "wss://127.0.0.1:8443/x"})
	if b := BrokerState(); !b.Equal(Broker{8443, addrs("127.0.0.1"), ""}) {
		t.Error(b)
	}
	settings(t, nil)
	if _, err := NewState(nil, nil, kernelChooses(nil), nil, Broker{Error: "the broker wss://x:99999 has no host or port"}, nil, nil); err == nil {
		t.Error("a broker that cannot be told")
	}
}

func TestABadSettingStopsTheRules(t *testing.T) {
	_, _, err := rulesCase{conf: map[string]string{"BLOCK_NETS": "26.0.0.0/8,nonsense"}}.state(t)
	if err == nil || err.Error() != `"nonsense" is not an IPv4 or IPv6 network` {
		t.Error(err)
	}
}

func TestMissingSettingsStopTheRules(t *testing.T) {
	settings(t, map[string]string{"BLOCK_NETS": "26.0.0.0/8"})
	if err := os.Remove(Conf); err != nil {
		t.Fatal(err)
	}
	found := parse(t, route(via("203.0.113.254")))
	if s, err := NewState(nil, found, kernelChooses(found), interfaces(nil), Broker{}, nil, nil); err == nil {
		t.Error("rules without BLOCK_NETS:", s.Blocked())
	}
	if len(Setting("BLOCK_NETS")) != 0 {
		t.Error("a setting of no file")
	}
}

func TestTheFirstOfASettingCounts(t *testing.T) {
	settings(t, nil)
	if err := os.WriteFile(Conf, []byte("BLOCK_NETS=26.0.0.0/8, 27.0.0.0/8\nBLOCK_NETS=\nPOOL=cm.example.org\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	equal(t, Setting("BLOCK_NETS"), []string{"26.0.0.0/8", "27.0.0.0/8"})
	equal(t, Setting("POOL"), []string{"cm.example.org"})
}

func TestEqualStatesMakeEqualRules(t *testing.T) {
	a, _ := rules(t, rulesCase{})
	b, _ := rules(t, rulesCase{})
	c, _ := rules(t, rulesCase{conf: map[string]string{"BLOCK_NETS": "26.0.0.0/8"}})
	if !a.Equal(b) || a.Equal(c) || a.Equal(nil) {
		t.Error("equality")
	}
}

// In WSL, Windows' report adds its networks to those refused, and decides
// whether its default route may be used.

const windowsReport = "HostAddresses = 128.104.10.5, 172.28.0.1\nHostNets = 10.1.0.0/16, 128.104.10.0/24, 172.28.0.0/20\n" +
	"DefaultRouteOK = True\nNetworkingMode = nat\nTime = 95\n"

func host(t *testing.T, text *string, wsl bool) (*WindowsReport, error) {
	t.Helper()
	settings(t, nil)
	if wsl {
		if err := os.Mkdir(Windows, 0o755); err != nil {
			t.Fatal(err)
		}
		if text != nil {
			if err := os.WriteFile(filepath.Join(Windows, "host"), []byte(*text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	now := 100.0
	return windowsHost(&now)
}

func ptr(s string) *string { return &s }

func TestNotWSL(t *testing.T) {
	if w, err := host(t, nil, false); w != nil || err != nil {
		t.Error(w, err)
	}
}

func TestAFreshReport(t *testing.T) {
	w, err := host(t, ptr(windowsReport), true)
	if err != nil || !w.Usable {
		t.Fatal(w, err)
	}
	equal(t, texts(w.Refused), []string{"10.1.0.0/16", "128.104.10.0/24", "172.28.0.0/20", "128.104.10.5/32", "172.28.0.1/32"})
}

func TestWhatLeavesNoWayOut(t *testing.T) {
	for _, text := range []*string{nil, ptr(strings.Replace(windowsReport, "Time = 95", "Time = 80", 1)),
		ptr(strings.Replace(windowsReport, "Time = 95", "Time = 101", 1)),
		ptr(strings.Replace(windowsReport, "DefaultRouteOK = True", "DefaultRouteOK = False", 1)),
		ptr(strings.Replace(windowsReport, "NetworkingMode = nat", "NetworkingMode = mirrored", 1)),
		ptr(strings.Replace(windowsReport, "Time = 95\n", "", 1))} {
		if w, err := host(t, text, true); err != nil || w.Usable {
			t.Error(text, w, err)
		}
	}
}

func TestABadNetworkStopsTheRules(t *testing.T) {
	if _, err := host(t, ptr(strings.Replace(windowsReport, "10.1.0.0/16", "ten", 1)), true); err == nil {
		t.Error("ten")
	}
}

func windowsRules(t *testing.T, w *WindowsReport) (*State, string) {
	t.Helper()
	settings(t, nil)
	found := parse(t, route(via("172.28.0.1")), route(dst("172.28.0.0", 20), scope(253)))
	s, err := NewState(addrs("203.0.113.50"), found, kernelChooses(found), interfaces(nil), Broker{443, addrs("198.51.100.9", "128.104.10.7"), ""}, nil, w)
	if err != nil {
		t.Fatal(err)
	}
	return s, Rules(s, Comment)
}

func TestWindowsNetworksAreRefused(t *testing.T) {
	w, err := host(t, ptr(windowsReport), true)
	if err != nil {
		t.Fatal(err)
	}
	s, text := windowsRules(t, w)
	if !strings.Contains(text, `elements = { "lan0" . 172.28.0.1 }`) || !strings.Contains(text, "128.104.10.0/24") ||
		!slices.Contains(strings.Split(s.Blocked(), ","), "128.104.10.0/24") {
		t.Error(text)
	}
	// The broker is not reached on Windows' networks.
	if !strings.Contains(text, "ip daddr { 198.51.100.9 } tcp dport 443 accept") {
		t.Error(text)
	}
}

func TestHTCondorReachesAccessPointsOnWindowsLANsAlone(t *testing.T) {
	report := "HostAddresses = 198.51.100.5, 172.28.0.1\nHostNets = 10.1.0.0/16, 172.28.0.0/20, 198.51.100.0/24, 198.51.100.5/32\n" +
		"HostLANs = 198.51.100.0/24, 198.51.100.5/32\nDefaultRouteOK = True\nNetworkingMode = nat\nTime = 95\n"
	w, err := host(t, ptr(report), true)
	if err != nil {
		t.Fatal(err)
	}
	// Windows itself, its VPN's network and its own switch's, but not its LAN
	equal(t, texts(w.NotLANs), []string{"10.1.0.0/16", "172.28.0.0/20", "198.51.100.5/32", "172.28.0.1/32"})
	s, text := windowsRules(t, w)
	if !strings.Contains(text, accessPoints) {
		t.Error(text)
	}
	for _, n := range []string{"10.1.0.0/16", "172.28.0.0/20", "198.51.100.5/32", "172.28.0.1/32"} {
		if !slices.Contains(s.NotAccessPoints, netip.MustParsePrefix(n)) {
			t.Error(n)
		}
	}
	if slices.Contains(s.NotAccessPoints, netip.MustParsePrefix("198.51.100.0/24")) {
		t.Error("the LAN")
	}
	// The jobs are refused the LAN as before.
	if !slices.Contains(strings.Split(s.Blocked(), ","), "198.51.100.0/24") {
		t.Error(s.Blocked())
	}
	// A report that does not say which are the LANs has none.
	w, err = host(t, ptr(windowsReport), true)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, texts(w.NotLANs), texts(w.Refused))
}

func TestWithoutAUsableDefaultRouteThereIsNoGateway(t *testing.T) {
	w, err := host(t, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	s, text := windowsRules(t, w)
	if len(s.Nexthops) != 0 || len(s.Gateways) != 0 || strings.Contains(text, `"lan0" . 172.28.0.1`) || !strings.Contains(text, "tcp dport 9618 accept") {
		t.Error(text)
	}
}

func TestTheNameServersThatJobsReach(t *testing.T) {
	a := netip.MustParseAddr
	s := &State{Resolvers: addrs("9.9.9.9", "10.8.0.53", "192.168.1.1", "192.168.1.2")}
	s.ResolverHops = []ResolverHop{{a("9.9.9.9"), Nexthop{"lan0", a("192.168.1.254")}}, {a("192.168.1.1"), Nexthop{"lan0", a("192.168.1.1")}}}
	s.LocalResolvers = addrs("192.168.1.2")
	if got := s.NameServers(); got != nil {
		t.Errorf("without a way out: %v", got)
	}
	s.Nexthops = []Nexthop{{"lan0", a("192.168.1.254")}}
	equal(t, texts(s.NameServers()), []string{"9.9.9.9", "192.168.1.1", "192.168.1.2"})
}

func TestTheWaysToANameServerAreTheKernelsChoice(t *testing.T) {
	links := interfaces(nil)
	n := &Network{Nexthops: []Nexthop{{"lan0", netip.MustParseAddr("203.0.113.254")}}}
	server := netip.MustParseAddr("198.51.100.53")
	for name, c := range map[string]struct {
		found []byte
		want  []string
	}{
		"through a gateway that leads out":          {route(via("203.0.113.254")), []string{"lan0 203.0.113.254"}},
		"on the network of an interface":            {route(dst("198.51.100.0", 24), scope(rtScopeLink)), []string{"lan0 198.51.100.53"}},
		"through another gateway":                   {route(dst("198.51.100.0", 24), via("203.0.113.1")), nil},
		"through a tunnel":                          {route(dst("198.51.100.0", 24), scope(rtScopeLink), oif(vpn)), nil},
		"through an interface the rules can't name": {route(dst("198.51.100.0", 24), scope(rtScopeLink), oif(8)), nil},
		"refused":           {route(dst("198.51.100.0", 24), kind(7)), nil},
		"either way of two": {route(dst("198.51.100.0", 24), multipath(through("203.0.113.254"), hop{"", vpn})), []string{"lan0 203.0.113.254"}},
	} {
		var got []string
		for _, h := range n.ResolverHopsOf(server, parse(t, c.found), links) {
			if h.Server != server {
				t.Error(name, h)
			}
			got = append(got, h.Interface+" "+h.Gateway.String())
		}
		if !slices.Equal(got, c.want) {
			t.Error(name, got)
		}
	}
}

func TestAReportOfNoNetworksChangesNothing(t *testing.T) {
	a, _ := windowsRules(t, nil)
	b, _ := windowsRules(t, &WindowsReport{Usable: true})
	if !a.Equal(b) {
		t.Error("a report of no networks")
	}
}

func TestTheRulesInFull(t *testing.T) {
	s, _ := rules(t, rulesCase{})
	want := `table inet chtc_spark {}
delete table inet chtc_spark
table inet htc_ep {}
delete table inet htc_ep
table inet htc_ep {
    comment "htc-ep guard 0011"
    set blocked {
        type ipv4_addr
        flags interval
        auto-merge
        elements = { 0.0.0.0/8, 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, 169.254.0.0/16, 127.0.0.0/8, 192.0.0.0/24, 198.18.0.0/15, 224.0.0.0/4, 240.0.0.0/4, 168.63.129.16/32 }
    }
    # The gateways of the routes the kernel chooses for the internet, not through a
    # tunnel, with the interface they lead out of
    set gateways {
        type ifname . ipv4_addr
        elements = { "lan0" . 203.0.113.254 }
    }
    # The ways to this machine's name servers: each, the interface of the route the
    # kernel chooses for the jobs to it, and the next hop, a gateway or the name server
    # itself
    set resolvers {
        type ipv4_addr . ifname . ipv4_addr
        elements = { 203.0.113.53 . "lan0" . 203.0.113.53 }
    }
    # Where HTCondor's daemons may not reach an access point, even out of a way out
    set not_access_points {
        type ipv4_addr
        flags interval
        auto-merge
        elements = { 0.0.0.0/8, 127.0.0.0/8, 168.63.129.16/32, 169.254.0.0/16, 192.0.0.0/24, 198.18.0.0/15, 203.0.113.254/32, 224.0.0.0/4, 240.0.0.0/4 }
    }
    chain from_container {
        ct state established,related accept
        # This machine, and the ports that it publishes for containers
        fib daddr type { local, broadcast, multicast } reject with icmpx admin-prohibited
        ct status dnat reject with icmpx admin-prohibited
        meta nfproto ipv6 drop
        meta l4proto { tcp, udp } th dport 53 ip daddr . oifname . rt ip nexthop @resolvers accept
        iifname { "htc-ep0", "chtc-ep0" } ip daddr { 203.0.113.50 } tcp dport 9618 accept
        iifname { "htc-ep0", "chtc-ep0" } oifname { "lan0" } ip daddr != @not_access_points tcp dport 9618 accept
        ip daddr @blocked reject with icmp admin-prohibited
        oifname . ip daddr @gateways reject with icmp admin-prohibited
        tcp dport 25 reject
        # Out through a gateway, or not at all
        oifname . rt ip nexthop @gateways accept
        reject with icmpx admin-prohibited
    }
    chain forward {
        type filter hook forward priority -10; policy accept;
        iifname { "htc-ep0", "chtc-ep0", "chtc-jobs0" } jump from_container
        oifname { "htc-ep0", "chtc-ep0", "chtc-jobs0" } ct state new drop
    }
    chain input {
        type filter hook input priority -10; policy accept;
        iifname { "htc-ep0", "chtc-ep0", "chtc-jobs0" } ct state established,related accept
        iifname { "htc-ep0", "chtc-ep0", "chtc-jobs0" } reject
    }
}
`
	if got := Rules(s, "htc-ep guard 0011"); got != want {
		t.Errorf("got\n%s", got)
	}
}
