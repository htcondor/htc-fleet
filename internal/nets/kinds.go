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

import "slices"

// wayOutKinds are the kinds of interface, as the kernel names them in
// IFLA_INFO_KIND, that traffic may leave a machine through: network
// hardware, which has no kind (""), and what joins it to the machine's
// networks without a tunnel.
var wayOutKinds = []string{"", "bridge", "bond", "team", "vlan", "macvlan", "ipvlan", "veth"}

// WayOutKind is whether an interface of a kind may lead out of a machine.
// Every other kind is a tunnel: tun (as tap interfaces are too, such as
// ZeroTier's and OpenVPN's), wireguard, gre, vxlan, and any kind not known
// here.
func WayOutKind(kind string) bool { return slices.Contains(wayOutKinds, kind) }
