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

// Package nets reads lists of IP networks as fleet settings write them, and
// tells which kinds of interface lead out of a machine.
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
