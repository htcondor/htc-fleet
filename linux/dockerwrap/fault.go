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

package dockerwrap

import (
	"context"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// MachineFault is why no job may start at the moment, or "". The network is
// a setting of HTC_EP_JOB_NETWORK. It takes at most 4 seconds, within the
// owner probe's 5.
func MachineFault(network string) string {
	if _, ok := htcep.Networks[network]; !ok {
		return "there is no job network " + network
	}
	return machineFault(context.Background(), network)
}

func machineFault(ctx context.Context, network string) string {
	if _, ok := htcep.BlockedNetworks(); !ok {
		return "the firewall is not in place"
	}
	if network == "vpn" {
		if report, _ := htcep.Read(htcep.Local + "/vpn"); !htcep.Fresh(report, 15) {
			return "the VPN is not running"
		}
	}
	if network == "nat" && !htcep.WayOut() {
		return "this machine has no way to the internet"
	}
	if network == "nat" && !htcep.NameServer() {
		return "no name server can be reached"
	}
	n := htcep.Networks[network]
	seen, err := output(ctx, 4*time.Second, docker, "network", "inspect", "-f",
		`{{.Driver}} {{index .Options "com.docker.network.bridge.name"}}`, n.Name)
	if err != nil {
		return "there is no network " + n.Name
	}
	if strings.TrimSpace(seen) != strings.TrimSpace(n.Driver+" "+n.Bridge) {
		return "network " + n.Name + " is not ours"
	}
	return ""
}
