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
	"fmt"
	"net/netip"
	"slices"
	"syscall"
	"testing"
)

func TestParse(t *testing.T) {
	got, err := Parse("10.1.2.3/8,,192.168.1.1,2001:db8::1/32")
	if err != nil || len(got) != 3 || got[0].String() != "10.0.0.0/8" || got[1].String() != "192.168.1.1/32" || got[2].String() != "2001:db8::/32" {
		t.Errorf("%v %v", got, err)
	}
	for _, bad := range []string{"10.0.0.0/255.0.0.0", "10.0.0.0/08", "fe80::1%eth0", "::ffff:10.0.0.1", "10.0.0.0/33", "x", " 10.0.0.1"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestWayOutKinds(t *testing.T) {
	for kind, want := range map[string]bool{"": true, "bridge": true, "veth": true, "vlan": true, "bond": true,
		"tun": false, "wireguard": false, "gre": false, "gretap": false, "vxlan": false, "ipip": false, "something new": false} {
		if WayOutKind(kind) != want {
			t.Errorf("%q: %v", kind, !want)
		}
	}
}

func TestRouteQuery(t *testing.T) {
	q := RouteQuery(netip.MustParseAddr("1.1.1.1"))
	if len(q) != 20 || q[0] != afInet || q[1] != 32 || binary.NativeEndian.Uint32(q[8:]) != rtmFFibMatch ||
		binary.NativeEndian.Uint16(q[12:]) != 8 || binary.NativeEndian.Uint16(q[14:]) != rtaDst || !slices.Equal(q[16:], []byte{1, 1, 1, 1}) {
		t.Errorf("%v", q)
	}
	q = RouteQuery(netip.MustParseAddr("2400::1"))
	if len(q) != 32 || q[0] != afInet6 || q[1] != 128 || binary.NativeEndian.Uint16(q[12:]) != 20 {
		t.Errorf("%v", q)
	}
	for _, a := range Probes4 {
		if !a.Is4() || !a.IsGlobalUnicast() || a.IsPrivate() {
			t.Errorf("%v", a)
		}
	}
	for _, a := range Probes6 {
		if !a.Is6() || !netip.MustParsePrefix("2000::/3").Contains(a) {
			t.Errorf("%v", a)
		}
	}
}

func TestNoRoute(t *testing.T) {
	if !NoRoute(fmt.Errorf("asking: %w", syscall.ENETUNREACH)) || NoRoute(syscall.EPERM) || NoRoute(errors.New("x")) || NoRoute(nil) {
		t.Error("NoRoute")
	}
}

func TestForwardQuery(t *testing.T) {
	q := ForwardQuery(netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("172.30.0.2"), 9)
	if len(q) != 36 || q[1] != 32 || q[2] != 32 || binary.NativeEndian.Uint16(q[22:]) != rtaSrc || !slices.Equal(q[24:28], []byte{172, 30, 0, 2}) ||
		binary.NativeEndian.Uint16(q[30:]) != rtaIif || binary.NativeEndian.Uint32(q[32:]) != 9 {
		t.Errorf("%v", q)
	}
}
