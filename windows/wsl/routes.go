package wsl

import (
	"net/netip"
	"slices"
	"strings"
)

// A Route is one of Windows' IPv4 routes.
type Route struct {
	Prefix   netip.Prefix
	NextHop  netip.Addr // unspecified for a network Windows is directly on
	Metric   uint32     // the route's metric plus its interface's
	Hardware bool       // its interface is a hardware interface
	Up       bool       // its interface is up
}

// Host is Windows' side of the network, as the link writes it to
// /run/htc-wsl/host.
type Host struct {
	Addresses []netip.Addr
	Nets      []netip.Prefix
	// LANs are those of Nets that Windows reaches through its network
	// hardware alone, and through no VPN's adapter.
	LANs           []netip.Prefix
	DefaultRouteOK bool
	Mode           string // the WSL networking mode, "nat" if all is as expected
}

// fixed are networks that guard refuses anyway, and that need not be listed.
var fixed = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
}

// HostFrom works out what jobs may not reach from Windows' routes and its
// addresses. Every route that is not a default route is one of Windows'
// networks; it is one of its LANs if every route to it leaves through a
// hardware interface. The best default route must leave through a hardware
// interface: one through a VPN's adapter, or none, makes DefaultRouteOK
// false.
func HostFrom(routes []Route, addrs []netip.Addr, mode string) Host {
	h := Host{Mode: mode}
	seen := map[netip.Prefix]bool{}
	lan := map[netip.Prefix]bool{}
	var best *Route
	for i := range routes {
		r := &routes[i]
		if !r.Prefix.Addr().Is4() || !r.Up {
			continue
		}
		if r.Prefix.Bits() == 0 {
			if best == nil || r.Metric < best.Metric || r.Metric == best.Metric && !r.Hardware {
				best = r
			}
			continue
		}
		p := r.Prefix.Masked()
		if covered(p) {
			continue
		}
		if seen[p] {
			lan[p] = lan[p] && r.Hardware
			continue
		}
		seen[p], lan[p] = true, r.Hardware
		h.Nets = append(h.Nets, p)
	}
	for _, a := range addrs {
		if a.Is4() && !a.IsLoopback() && !slices.Contains(h.Addresses, a) {
			h.Addresses = append(h.Addresses, a)
		}
	}
	slices.SortFunc(h.Nets, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr())*64 + a.Bits() - b.Bits() })
	for _, n := range h.Nets {
		if lan[n] {
			h.LANs = append(h.LANs, n)
		}
	}
	slices.SortFunc(h.Addresses, netip.Addr.Compare)
	h.DefaultRouteOK = best != nil && best.Hardware && best.NextHop.IsValid() && !best.NextHop.IsUnspecified()
	return h
}

func joinPrefixes(nets []netip.Prefix) string {
	out := make([]string, 0, len(nets))
	for _, n := range nets {
		out = append(out, n.String())
	}
	return strings.Join(out, ", ")
}

func covered(p netip.Prefix) bool {
	for _, f := range fixed {
		if f.Bits() <= p.Bits() && f.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

// Report is the host as the report that the link writes.
func (h Host) Report() *Report {
	addrs := make([]string, 0, len(h.Addresses))
	for _, a := range h.Addresses {
		addrs = append(addrs, a.String())
	}
	return NewReport(KindHost).
		Set("HostAddresses", strings.Join(addrs, ", ")).
		Set("HostNets", joinPrefixes(h.Nets)).
		Set("HostLANs", joinPrefixes(h.LANs)).
		Set("DefaultRouteOK", titleBool(h.DefaultRouteOK)).
		Set("NetworkingMode", h.Mode)
}
