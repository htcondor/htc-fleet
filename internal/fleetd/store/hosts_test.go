package store

import (
	"errors"
	"slices"
	"testing"
	"time"
)

// idsOf are the ids of hosts, in their order.
func idsOf(hosts []*Host) []string {
	out := []string{}
	for _, h := range hosts {
		out = append(out, h.ID)
	}
	return out
}

// Staff hide only a revoked machine. Lists leave it out, nothing of it goes,
// and what it did still counts.
func TestHidden(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	stan, olive := Actor{Principal: "i,stan", Name: "Stan"}, Actor{Principal: "olive", Name: "Olive"}
	t0 := x.at
	one, two := x.ownedHost(olive, "a"), x.ownedHost(olive, "b")
	x.at = t0.Add(30 * time.Hour)
	x.busy(one, t0, 30)
	x.busy(two, t0, 2)

	if err := x.SetHidden(ctx, stan, one, true); !errors.Is(err, ErrState) {
		t.Errorf("an active machine: %v", err)
	}
	if err := x.SetHidden(ctx, stan, "no-such-machine", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("no machine: %v", err)
	}
	noErr(t, x.Revoke(ctx, stan, two))
	sums, err := x.OwnerSums(ctx)
	noErr(t, err)
	did, err := x.HostSums(ctx, nil, t0, x.at)
	noErr(t, err)
	if err := x.SetHidden(ctx, stan, two, false); !errors.Is(err, ErrState) {
		t.Errorf("listed again before it was hidden: %v", err)
	}

	x.at = x.at.Add(time.Minute)
	noErr(t, x.SetHidden(ctx, stan, two, true))
	if err := x.SetHidden(ctx, stan, two, true); !errors.Is(err, ErrState) {
		t.Errorf("hidden twice: %v", err)
	}
	h, err := x.Host(ctx, two)
	if err != nil || !h.HiddenAt.Equal(x.at) || h.State != StateRevoked {
		t.Errorf("%+v, %v", h, err)
	}
	list := func(name string, hosts []*Host, err error, want ...string) {
		t.Helper()
		slices.Sort(want)
		got := idsOf(hosts)
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: got %v, %v; want %v", name, got, err, want)
		}
	}
	hosts, err := x.ListedHosts(ctx, false)
	list("listed", hosts, err, one)
	hosts, err = x.ListedHosts(ctx, true)
	list("listed with the hidden ones", hosts, err, one, two)
	hosts, err = x.Hosts(ctx)
	list("all", hosts, err, one, two)
	hosts, err = x.HostsOwnedBy(ctx, "olive")
	list("the owner's", hosts, err, one)

	// What it did counts as before.
	if got, err := x.OwnerSums(ctx); err != nil || got["olive"] != sums["olive"] || got["olive"].WorkingSeconds != 32*3600 {
		t.Errorf("once hidden: %+v, %v; before %+v", got, err, sums)
	}
	if got, err := x.HostSums(ctx, nil, t0, x.at); err != nil || got[two] == nil || got[two].JobsDone != did[two].JobsDone {
		t.Errorf("once hidden: %+v, %v", got[two], err)
	}
	if got := x.audited(MachineHidden); len(got) != 1 || got[0].HostID != two || got[0].Actor.Principal != stan.Principal {
		t.Errorf("%+v", got)
	}

	noErr(t, x.SetHidden(ctx, stan, two, false))
	if h, err := x.Host(ctx, two); err != nil || !h.HiddenAt.IsZero() {
		t.Errorf("listed again: %+v, %v", h, err)
	}
	hosts, err = x.ListedHosts(ctx, false)
	list("listed again", hosts, err, one, two)
	if got := x.audited(MachineShown); len(got) != 1 || got[0].HostID != two || got[0].Actor.Principal != stan.Principal {
		t.Errorf("%+v", got)
	}
}
