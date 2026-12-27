package dockerwrap

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// MachineFault is why no job may start at the moment, or "". The network is
// a setting of HTC_EP_JOB_NETWORK. It is an error if the guard's or the
// VPN's report is fresh but cannot be read.
func MachineFault(network string) (string, error) {
	if _, ok := htcep.Networks[network]; !ok {
		return "", fmt.Errorf("there is no job network %s", htcep.Quote(network))
	}
	return machineFault(context.Background(), network)
}

func machineFault(ctx context.Context, network string) (string, error) {
	if _, ok, err := htcep.CheckBlockedNetworks(); err != nil || !ok {
		return "the firewall is not in place", err
	}
	if network == "vpn" {
		report, _ := htcep.Read(htcep.Local + "/vpn")
		if fresh, err := htcep.CheckFresh(report, 15); err != nil || !fresh {
			return "the VPN is not running", err
		}
	}
	n := htcep.Networks[network]
	seen, err := output(ctx, 10*time.Second, docker, "network", "inspect", "-f",
		`{{.Driver}} {{index .Options "com.docker.network.bridge.name"}}`, n.Name)
	if err != nil {
		return "there is no network " + n.Name, nil
	}
	if htcep.TrimSpace(seen) != strings.TrimSpace(n.Driver+" "+n.Bridge) {
		return "network " + n.Name + " is not ours", nil
	}
	return "", nil
}
