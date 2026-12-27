package htcep

import (
	"net/netip"
)

// BlockedNetworksAt is BlockedNetworks with the guard's report at another
// path, as in a container that has a copy of it.
func BlockedNetworksAt(report string) ([]netip.Prefix, bool) {
	text, _ := Read(report)
	return blockedIn(text, Uptime())
}
