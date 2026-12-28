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

import "testing"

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
