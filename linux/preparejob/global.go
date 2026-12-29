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

package preparejob

import "net/netip"

// Networks that are not globally reachable, as IANA's special-purpose
// address registries list them, and the exceptions within them.
var (
	shared   = netip.MustParsePrefix("100.64.0.0/10")
	private4 = prefixes("0.0.0.0/8", "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24",
		"192.0.0.170/31", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"240.0.0.0/4", "255.255.255.255/32")
	public4  = prefixes("192.0.0.9/32", "192.0.0.10/32")
	private6 = prefixes("::1/128", "::/128", "::ffff:0:0/96", "100::/64", "2001::/23", "2001:db8::/32",
		"2002::/16", "3fff::/20", "fc00::/7", "fe80::/10")
	public6  = prefixes("2001:1::1/128", "2001:1::2/128", "2001:3::/32", "2001:4:112::/48", "2001:20::/28", "2001:30::/28")
	unicast6 = netip.MustParsePrefix("2000::/3") // IANA's global unicast
	// NAT64 prefixes, which reach the IPv4 address within
	nat64      = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local = netip.MustParsePrefix("64:ff9b:1::/48")
)

func prefixes(text ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(text))
	for i, t := range text {
		out[i] = netip.MustParsePrefix(t)
	}
	return out
}

func in(nets []netip.Prefix, a netip.Addr) bool {
	for _, n := range nets {
		if n.Contains(a) {
			return true
		}
	}
	return false
}

// global is whether an address is globally reachable. An IPv4 address
// mapped into IPv6 is as the IPv4 address is, and so is one in a NAT64
// prefix. A local NAT64 prefix may be of any length from /48 to /96, which
// places the IPv4 address differently, so an address in it is global only
// if the IPv4 address is wherever it could be. Other IPv6 addresses are
// global only within 2000::/3.
func global(a netip.Addr) bool {
	switch {
	case a.Is4():
		return !shared.Contains(a) && (!in(private4, a) || in(public4, a))
	case a.Is4In6():
		return global(a.Unmap())
	case nat64.Contains(a):
		return global(embedded(a, 96))
	case nat64Local.Contains(a):
		for _, length := range []int{48, 56, 64, 96} {
			if !global(embedded(a, length)) {
				return false
			}
		}
		return true
	}
	return unicast6.Contains(a) && (!in(private6, a) || in(public6, a))
}

// toIPv4 are the IPv4 addresses that an IPv6 address leads to: the one
// mapped into it, or the one after a NAT64 prefix, or, in a local NAT64
// prefix, each that a prefix of a length from /48 to /96 places there. An
// IPv4 address or another IPv6 address leads to none.
func toIPv4(a netip.Addr) []netip.Addr {
	switch {
	case a.Is4In6():
		return []netip.Addr{a.Unmap()}
	case nat64.Contains(a):
		return []netip.Addr{embedded(a, 96)}
	case nat64Local.Contains(a):
		var out []netip.Addr
		for _, length := range []int{48, 56, 64, 96} {
			out = append(out, embedded(a, length))
		}
		return out
	}
	return nil
}

// embedded is the IPv4 address within an IPv6 address after a NAT64 prefix
// of a length, as RFC 6052 places it: after the prefix, skipping bits 64 to
// 71.
func embedded(a netip.Addr, length int) netip.Addr {
	b := a.As16()
	if length == 96 {
		return netip.AddrFrom4([4]byte(b[12:]))
	}
	rest := append(b[:8:8], b[9:]...)
	return netip.AddrFrom4([4]byte(rest[length/8 : length/8+4]))
}
