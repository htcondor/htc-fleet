package dockerwrap

import (
	"context"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// MachineFault is why no job may start at the moment, or "". The network is
// a setting of HTC_EP_JOB_NETWORK.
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
	n := htcep.Networks[network]
	seen, err := output(ctx, 10*time.Second, docker, "network", "inspect", "-f",
		`{{.Driver}} {{index .Options "com.docker.network.bridge.name"}}`, n.Name)
	if err != nil {
		return "there is no network " + n.Name
	}
	if strings.TrimSpace(seen) != strings.TrimSpace(n.Driver+" "+n.Bridge) {
		return "network " + n.Name + " is not ours"
	}
	return ""
}
