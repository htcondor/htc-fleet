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
	"cmp"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"syscall"

	"github.com/htcondor/htc-fleet/internal/nets"
)

// conn is a netlink socket to the kernel's routing.
type conn interface {
	Send([]byte) error
	Recv([]byte) (int, error)
	Close() error
}

// dial opens a netlink socket to the kernel's routing; only Linux has one.
var dial = dialRoute

// dump sends a dump request, and gives the payloads of the kernel's answers
// of one type that keep holds for. A dump that the kernel says was
// interrupted by a change is asked for again, up to 10 times.
func dump(what string, requestType uint16, request []byte, answerType uint16, keep func([]byte) bool) ([][]byte, error) {
	for range 10 {
		found, interrupted, err := dumpOnce(what, requestType, request, answerType, keep)
		if err != nil {
			return nil, err
		}
		if !interrupted {
			return found, nil
		}
	}
	return nil, fmt.Errorf("the %s kept changing while they were listed", what)
}

func dumpOnce(what string, requestType uint16, request []byte, answerType uint16, keep func([]byte) bool) ([][]byte, bool, error) {
	c, err := dial()
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = c.Close() }()
	header := make([]byte, 16, 16+len(request))
	binary.NativeEndian.PutUint32(header, uint32(16+len(request))) // #nosec G115 -- a small request
	binary.NativeEndian.PutUint16(header[4:], requestType)
	binary.NativeEndian.PutUint16(header[6:], nlmFRequest|nlmFDump)
	binary.NativeEndian.PutUint32(header[8:], 1)
	if err := c.Send(append(header, request...)); err != nil {
		return nil, false, err
	}
	var found [][]byte
	interrupted := false
	buf := make([]byte, 1<<20)
	for done := false; !done; {
		n, err := c.Recv(buf)
		if err != nil {
			return nil, false, err
		}
		for _, m := range Messages(buf[:n]) {
			interrupted = interrupted || m.Flags&nlmFDumpIntr != 0
			switch {
			case m.Type == nlmsgDone:
				done = true
			case m.Type == nlmsgError:
				if len(m.Payload) < 4 {
					return nil, false, fmt.Errorf("listing the %s: an error message of %d bytes is too short", what, len(m.Payload))
				}
				if code := -int32(binary.NativeEndian.Uint32(m.Payload)); code != 0 { // #nosec G115 -- the kernel's errno
					return nil, false, fmt.Errorf("listing the %s: %w", what, syscall.Errno(code))
				}
				done = true
			case m.Type == answerType && keep(m.Payload):
				found = append(found, slices.Clone(m.Payload))
			}
		}
	}
	return found, interrupted, nil
}

// Routes are every IPv4 route, in every table, as the kernel has them now.
func Routes() ([]Route, error) { return routesOf(afInet) }

func routesOf(family byte) ([]Route, error) {
	request := make([]byte, 12)
	request[0] = family
	// A kernel without the family asked for, such as IPv6 when it is turned
	// off, answers with the routes of every family.
	found, err := dump("routes", rtmGetRoute, request, rtmNewRoute, func(p []byte) bool { return len(p) > 0 && p[0] == family })
	if err != nil {
		return nil, err
	}
	out := make([]Route, 0, len(found))
	for _, p := range found {
		r, err := ParseRoute(p)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Ways are the routes that the kernel chooses, after its policy rules, for
// traffic to the internet from the bridges that the rules guard: one for each
// of nets.Probes4, as Toward finds them. Each route is given once.
func Ways(toward Toward) ([]Route, error) {
	var out []Route
	for _, p := range nets.Probes4 {
		found, err := toward(p)
		if err != nil {
			return nil, err
		}
		for _, r := range found {
			if !slices.ContainsFunc(out, r.Equal) {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// Toward gives the routes that the kernel chooses for the jobs' traffic to
// an address, each once; none if no route leads there.
type Toward func(netip.Addr) ([]Route, error)

// Chooser is the kernel's Toward: for each bridge that the rules guard that
// exists with an IPv4 network, it asks as for traffic that arrives on the
// bridge from an address in its network, so that rules on the incoming
// interface or the source apply. While no bridge does, it asks as for this
// machine's own traffic.
func Chooser(links map[int32]Link) (Toward, error) {
	sources, err := bridgeSources(links)
	if err != nil {
		return nil, err
	}
	return func(dst netip.Addr) ([]Route, error) { return routesTo(dst, sources) }, nil
}

// source is where traffic from a bridge comes from: the bridge, by index,
// and an address in its network.
type source struct {
	index int32
	addr  netip.Addr
}

// bridgeSources are the bridges that the rules guard that exist with an IPv4
// network, each with an address in that network other than its own.
func bridgeSources(links map[int32]Link) ([]source, error) {
	request := make([]byte, 8)
	request[0] = afInet
	found, err := dump("addresses", rtmGetAddr, request, rtmNewAddr, func(p []byte) bool { return len(p) > 0 && p[0] == afInet })
	if err != nil {
		return nil, err
	}
	bridges := append([]string{jobs}, eps...)
	var out []source
	for _, p := range found {
		index, own, ok := ParseAddress(p)
		if !ok || !slices.Contains(bridges, links[index].Name) || own.Bits() > 30 {
			continue
		}
		a := own.Masked().Addr().Next()
		if a == own.Addr() {
			a = a.Next()
		}
		out = append(out, source{index, a})
	}
	slices.SortFunc(out, func(a, b source) int { return cmp.Compare(a.index, b.index) })
	return out, nil
}

// routesTo are the routes that the kernel chooses for traffic to dst from
// each of sources, or from this machine without any.
func routesTo(dst netip.Addr, sources []source) ([]Route, error) {
	type question struct {
		what    string
		request []byte
	}
	questions := []question{{"route to " + dst.String(), nets.RouteQuery(dst)}}
	if len(sources) > 0 {
		questions = nil
	}
	for _, s := range sources {
		questions = append(questions, question{fmt.Sprintf("route to %s from %s on interface %d", dst, s.addr, s.index),
			nets.ForwardQuery(dst, s.addr, s.index)})
	}
	var out []Route
	for _, q := range questions {
		payload, err := ask(q.what, rtmGetRoute, q.request, rtmNewRoute)
		if err != nil {
			return nil, err
		}
		if payload == nil {
			continue
		}
		r, err := ParseRoute(payload)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(out, r.Equal) {
			out = append(out, r)
		}
	}
	return out, nil
}

// ask sends a request that is not a dump and gives the payload of the
// kernel's answer of answerType, or none if the kernel answers that no route
// leads there, as nets.NoRoute says.
func ask(what string, requestType uint16, request []byte, answerType uint16) ([]byte, error) {
	c, err := dial()
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	header := make([]byte, 16, 16+len(request))
	binary.NativeEndian.PutUint32(header, uint32(16+len(request))) // #nosec G115 -- a small request
	binary.NativeEndian.PutUint16(header[4:], requestType)
	binary.NativeEndian.PutUint16(header[6:], nlmFRequest)
	binary.NativeEndian.PutUint32(header[8:], 1)
	if err := c.Send(append(header, request...)); err != nil {
		return nil, err
	}
	buf := make([]byte, 1<<16)
	for {
		n, err := c.Recv(buf)
		if err != nil {
			return nil, err
		}
		for _, m := range Messages(buf[:n]) {
			switch m.Type {
			case nlmsgError:
				if len(m.Payload) < 4 {
					return nil, fmt.Errorf("asking for the %s: an error message of %d bytes is too short", what, len(m.Payload))
				}
				code := syscall.Errno(-int32(binary.NativeEndian.Uint32(m.Payload))) // #nosec G115 -- the kernel's errno
				if code == 0 {
					continue
				}
				if nets.NoRoute(code) {
					return nil, nil
				}
				return nil, fmt.Errorf("asking for the %s: %w", what, code)
			case answerType:
				return slices.Clone(m.Payload), nil
			}
		}
	}
}

// Links are every interface, as the kernel has them now, by index.
func Links() (map[int32]Link, error) {
	found, err := dump("interfaces", rtmGetLink, make([]byte, 16), rtmNewLink, func(p []byte) bool { return len(p) >= 16 })
	if err != nil {
		return nil, err
	}
	out := map[int32]Link{}
	for _, p := range found {
		i, l := ParseLink(p)
		out[i] = l
	}
	return out, nil
}

// Peers are the far ends of this machine's IPv4 point-to-point addresses.
func Peers() ([]netip.Addr, error) { return peersOf(afInet) }

func peersOf(family byte) ([]netip.Addr, error) {
	request := make([]byte, 8)
	request[0] = family
	found, err := dump("addresses", rtmGetAddr, request, rtmNewAddr, func(p []byte) bool { return len(p) > 0 && p[0] == family })
	if err != nil {
		return nil, err
	}
	set := map[netip.Addr]bool{}
	for _, p := range found {
		if a, ok := ParsePeer(p); ok {
			set[a] = true
		}
	}
	return sortedAddrs(set), nil
}
