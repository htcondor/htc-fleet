package glance

import (
	"encoding/json"
	"testing"
)

func TestOffers(t *testing.T) {
	for _, c := range []struct {
		name    string
		g       Glance
		connect bool
		sw      Switch
		waiting string
		title   string
	}{
		{"new", Glance{State: NotConnected}, true, SwitchNone, "", "Not connected"},
		{"lending", Glance{Connected: true, State: Lending}, false, SwitchPause, "", "Lending"},
		{"paused by you", Glance{Connected: true, State: Paused, PausedBy: PausedByYou}, false, SwitchResume, "", "Paused"},
		{"paused by another", Glance{Connected: true, State: Paused, PausedBy: PausedByOther}, false, SwitchResume, "", "Paused"},
		{"paused by an administrator", Glance{Connected: true, State: Paused, PausedBy: PausedByAdministrator}, false, SwitchNone, "", "Paused"},
		{"switch off", Glance{Connected: true, State: Lending, SwitchOff: "Only administrators may."}, false, SwitchNone, "", "Lending"},
		{"waits", Glance{Service: "https://a.test", State: Waiting}, false, SwitchNone, "https://a.test", "Waiting for approval"},
		{"waits at another", Glance{Service: "https://a.test", WaitsAt: "https://b.test", State: Waiting}, false, SwitchNone, "https://b.test", "Waiting for approval"},
		{"enrolled elsewhere", Glance{State: NotConnected, EnrolledElsewhere: "https://b.test"}, false, SwitchNone, "", "Not connected"},
		{"not working", Glance{Connected: true, State: NotWorking}, false, SwitchPause, "", "Not working"},
		{"unknown state", Glance{State: "sleeping"}, true, SwitchNone, "", "Not connected"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := c.g.OffersConnect(); got != c.connect {
				t.Errorf("OffersConnect = %v", got)
			}
			if got := c.g.OfferedSwitch(); got != c.sw {
				t.Errorf("OfferedSwitch = %v", got)
			}
			if got := c.g.WaitingFleet(); got != c.waiting {
				t.Errorf("WaitingFleet = %q", got)
			}
			if got := c.g.Title(); got != c.title {
				t.Errorf("Title = %q", got)
			}
		})
	}
}

// The JSON is the console socket's, which the Mac app reads.
func TestJSON(t *testing.T) {
	g := Glance{Service: "https://a.test", Connected: true, State: Paused, Reason: "Paused by you.", PausedBy: PausedByYou,
		MachinePage: "https://a.test/machines/h1"}
	data, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"service":"https://a.test","connected":true,"state":"paused","reason":"Paused by you.",` +
		`"machine_page":"https://a.test/machines/h1","paused_by":"you"}`
	if string(data) != want {
		t.Errorf("%s", data)
	}
}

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
