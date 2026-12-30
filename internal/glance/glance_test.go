package glance

import "testing"

func TestFor(t *testing.T) {
	const ann, bob = "S-1-5-21-1-2-3-1001", "S-1-5-21-1-2-3-1002"
	other := Glance{State: Paused, PausedBy: PausedByOther, Reason: PausedReasons[PausedByOther], ScreenPauser: ann}
	for _, c := range []struct {
		g    Glance
		name string
		want Glance
	}{
		{other, ann, Glance{State: Paused, PausedBy: PausedByYou, Reason: "Paused by you."}},
		{other, bob, Glance{State: Paused, PausedBy: PausedByOther, Reason: PausedReasons[PausedByOther]}},
		{other, "", Glance{State: Paused, PausedBy: PausedByOther, Reason: PausedReasons[PausedByOther]}},
		{Glance{State: Paused, PausedBy: PausedByAdministrator, Reason: "Paused by an administrator."}, ann,
			Glance{State: Paused, PausedBy: PausedByAdministrator, Reason: "Paused by an administrator."}},
		{Glance{State: Lending, Reason: "Running a job.", ScreenPauser: ann}, ann, Glance{State: Lending, Reason: "Running a job."}},
	} {
		if got := c.g.For(c.name); got != c.want {
			t.Errorf("%+v.For(%q) = %+v, want %+v", c.g, c.name, got, c.want)
		}
	}
}
