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

package htcep

import (
	"strings"
	"testing"
)

func TestTheGuardsReport(t *testing.T) {
	report := "Time = 95\nBlockedNets = \"10.0.0.0/8,203.0.113.0/24\"\nGateways = \"203.0.113.254\"\n"
	if n, ok := blockedIn(report, 100); !ok || len(n) != 2 {
		t.Error(n, ok)
	}
	if !wayOutIn(report, 100) {
		t.Error("a way out")
	}
	// A VPN that takes all but one address
	most := "Time = 95\nBlockedNets = \"0.0.0.0/1,128.0.0.0/2,192.0.0.0/3,224.0.0.0/4,240.0.0.0/5,248.0.0.0/6,252.0.0.0/7," +
		"254.0.0.0/8,255.0.0.0/9,255.128.0.0/10,255.192.0.0/11,255.224.0.0/12,255.240.0.0/13,255.248.0.0/14,255.252.0.0/15," +
		"255.254.0.0/16,255.255.0.0/17,255.255.128.0/18,255.255.192.0/19,255.255.224.0/20,255.255.240.0/21,255.255.248.0/22," +
		"255.255.252.0/23,255.255.254.0/24,255.255.255.0/25,255.255.255.128/26,255.255.255.192/27,255.255.255.224/28," +
		"255.255.255.240/29,255.255.255.248/30,255.255.255.252/31,255.255.255.254/32\"\nGateways = \"192.168.1.1\"\n"
	if !wayOutIn(most, 100) || wayOutIn(strings.Replace(most, "254/32", "254/31", 1), 100) {
		t.Error("all but 255.255.255.255")
	}
	for _, r := range []string{
		"Time = 95\nBlockedNets = \"0.0.0.0/0,10.0.0.0/8\"\nGateways = \"\"\n",
		"Time = 95\nBlockedNets = \"0.0.0.0/1,10.0.0.0/8,128.0.0.0/1\"\nGateways = \"192.168.1.1\"\n",
		"Time = 95\nBlockedNets = \"0.0.0.0/2,64.0.0.0/2,128.0.0.0/1\"\nGateways = \"192.168.1.1\"\n",
		"Time = 95\nBlockedNets = \"0.0.0.0/0\"\nGateways = \"192.168.1.1\"\n",
		"Time = 95\nBlockedNets = \"10.0.0.0/8\"\n",
		"Time = 80\nBlockedNets = \"10.0.0.0/8\"\nGateways = \"203.0.113.254\"\n",
		"",
	} {
		if wayOutIn(r, 100) {
			t.Errorf("%q", r)
		}
	}
}

func TestTheGuardsReportOfNameServers(t *testing.T) {
	report := "Time = 95\nBlockedNets = \"10.0.0.0/8\"\nGateways = \"203.0.113.254\"\nNameServers = \"192.168.1.1,9.9.9.9\"\n"
	if !nameServerIn(report, 100) {
		t.Error("name servers")
	}
	for _, r := range []string{
		strings.Replace(report, `"192.168.1.1,9.9.9.9"`, `""`, 1),
		"Time = 95\nBlockedNets = \"10.0.0.0/8\"\nGateways = \"203.0.113.254\"\n",
		strings.Replace(report, "Time = 95", "Time = 80", 1),
		"",
	} {
		if nameServerIn(r, 100) {
			t.Errorf("%q", r)
		}
	}
}
