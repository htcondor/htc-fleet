// Package nets reads lists of IP networks as fleet settings write them.
package nets

import (
	"fmt"
	"net/netip"
	"strings"
)

// Parse reads a comma-separated list of IPv4 and IPv6 networks, skipping
// empty items. An address without a length is a network of one address. Bits
// beyond the length are cleared. IPv4-mapped IPv6 networks and addresses with
// a zone are refused.
func Parse(text string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for item := range strings.SplitSeq(text, ",") {
		if item == "" {
			continue
		}
		p, err := One(item)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// One reads a single network, as Parse reads each item.
func One(item string) (netip.Prefix, error) {
	var p netip.Prefix
	var err error
	if strings.Contains(item, "/") {
		p, err = netip.ParsePrefix(item)
	} else {
		var a netip.Addr
		if a, err = netip.ParseAddr(item); err == nil && a.Zone() == "" {
			p = netip.PrefixFrom(a, a.BitLen())
		}
	}
	if err != nil || !p.IsValid() || p.Addr().Is4In6() {
		return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 or IPv6 network", item)
	}
	return p.Masked(), nil
}
