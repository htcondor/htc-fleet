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
	private6 = prefixes("::1/128", "::/128", "::ffff:0:0/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32",
		"2002::/16", "3fff::/20", "fc00::/7", "fe80::/10")
	public6 = prefixes("2001:1::1/128", "2001:1::2/128", "2001:3::/32", "2001:4:112::/48", "2001:20::/28", "2001:30::/28")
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
// mapped into IPv6 is as the IPv4 address is.
func global(a netip.Addr) bool {
	switch {
	case a.Is4():
		return !shared.Contains(a) && (!in(private4, a) || in(public4, a))
	case a.Is4In6():
		return global(a.Unmap())
	}
	return !in(private6, a) || in(public6, a)
}
