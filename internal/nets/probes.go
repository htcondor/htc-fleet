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

package nets

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"slices"
	"syscall"
)

// Probes4 and Probes6 are addresses on the internet, one in each eighth of
// IPv4 but the last, multicast and reserved, and a few across IPv6's global
// unicast range. The route that the kernel chooses for each, after its
// policy rules, is how traffic leaves the machine for the internet; routes
// such as a VPN's 0.0.0.0/1 and 128.0.0.0/1 cover them as they cover the
// rest.
var (
	Probes4 = addrs("1.1.1.1", "34.0.0.1", "64.0.0.1", "100.0.0.1", "128.0.0.1", "160.0.0.1", "193.0.0.1")
	Probes6 = addrs("2400::1", "2600::1", "2a00::1")
)

func addrs(texts ...string) []netip.Addr {
	out := make([]netip.Addr, len(texts))
	for i, t := range texts {
		out[i] = netip.MustParseAddr(t)
	}
	return out
}

// From linux/rtnetlink.h: the numbers are the kernel's, so that this builds
// everywhere.
const (
	afInet       = 2
	afInet6      = 10
	rtaDst       = 1
	rtaSrc       = 2
	rtaIif       = 3
	rtmFFibMatch = 0x2000 // RTM_F_FIB_MATCH
)

// noRoute are the errors with which the kernel answers RouteQuery or
// ForwardQuery when no route leads to the address: none at all, one that
// refuses it (unreachable, prohibit, blackhole), a family that is turned off,
// or an incoming interface that is gone.
var noRoute = []syscall.Errno{syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.EACCES, syscall.EINVAL, syscall.ESRCH,
	syscall.EAFNOSUPPORT, syscall.ENODEV}

// NoRoute is whether an answer to RouteQuery says that no route leads to the
// address.
func NoRoute(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && slices.Contains(noRoute, errno)
}

// RouteQuery is the payload of an RTM_GETROUTE request for the route that
// the kernel chooses for traffic that this machine sends to dst, without a
// mark: an rtmsg with RTM_F_FIB_MATCH and RTA_DST. The kernel answers with
// that route as its table holds it, with each way it goes, or with an
// error if no route leads there.
func RouteQuery(dst netip.Addr) []byte {
	dst = dst.Unmap()
	family := byte(afInet6)
	if dst.Is4() {
		family = afInet
	}
	b := []byte{family, byte(dst.BitLen()), 0, 0, 0, 0, 0, 0} // #nosec G115 -- 32 or 128
	b = binary.NativeEndian.AppendUint32(b, rtmFFibMatch)
	return attribute(b, rtaDst, dst.AsSlice())
}

// ForwardQuery is RouteQuery for traffic that arrives on the interface iif
// from src, to be forwarded, as "ip route get DST from SRC iif NAME" asks:
// policy rules on the incoming interface or the source apply. src is of the
// family of dst, and the kernel forwards on iif.
func ForwardQuery(dst, src netip.Addr, iif int32) []byte {
	b := RouteQuery(dst)
	src = src.Unmap()
	b[2] = byte(src.BitLen()) // #nosec G115 -- 32 or 128
	b = attribute(b, rtaSrc, src.AsSlice())
	return attribute(b, rtaIif, binary.NativeEndian.AppendUint32(nil, uint32(iif))) // #nosec G115 -- an interface index
}

// attribute appends a netlink attribute, padded to 4 bytes.
func attribute(b []byte, kind uint16, value []byte) []byte {
	b = binary.NativeEndian.AppendUint16(b, uint16(4+len(value))) // #nosec G115 -- a few bytes
	b = binary.NativeEndian.AppendUint16(b, kind)
	b = append(b, value...)
	return append(b, make([]byte, (4-len(value)%4)%4)...)
}
