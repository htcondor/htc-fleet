package tray

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/htcondor/htc-fleet/internal/glance"
)

// texts is the menu in short: each item's text, with "*" for bold, "[x]" or
// "[ ]" for a check, "-" for a separator, and "!" for an action.
func texts(items []Item) []string {
	var out []string
	for _, it := range items {
		switch {
		case it.Separator:
			out = append(out, "-")
		case it.Action == OpenAtSignIn && it.Checked:
			out = append(out, "[x] "+it.Text)
		case it.Action == OpenAtSignIn:
			out = append(out, "[ ] "+it.Text)
		case it.Bold:
			out = append(out, "*"+it.Text)
		case it.Action != None:
			out = append(out, "!"+it.Text)
		default:
			out = append(out, it.Text)
		}
	}
	return out
}

func TestMenu(t *testing.T) {
	const fleet = "https://fleet.example.org"
	tail := []string{"-", "[x] Open at sign-in", "!Quit HTC Fleet"}
	for _, c := range []struct {
		name  string
		v     View
		want  []string
		state string
		tip   string
	}{
		{"service not running", View{NotRunning: true},
			[]string{"*Not connected", "The service that lends this PC is not running.", "-", "!Connect this PC…"},
			glance.NotConnected, "HTC Fleet: not connected"},
		{"cannot ask", View{Problem: "The pipe is busy."},
			[]string{"*Cannot tell how this PC is", "The pipe is busy.", "-", "!Connect this PC…"},
			glance.NotConnected, "HTC Fleet: cannot tell how this PC is"},
		{"new", View{Glance: &glance.Glance{Service: fleet, State: glance.NotConnected, Reason: "This machine is not connected to a fleet."}},
			[]string{"*Not connected", "This machine is not connected to a fleet.", "-", "!Connect this PC…"},
			glance.NotConnected, "HTC Fleet: Not connected. This machine is not connected to a fleet."},
		{"lending", View{Glance: &glance.Glance{Service: fleet, Connected: true, State: glance.Lending, Reason: "Ready for jobs.",
			MachinePage: fleet + "/machines/h1"}},
			[]string{"*Connected to fleet.example.org", "Lending: Ready for jobs.", "-", "!Pause lending", "!Open machine page"},
			glance.Lending, "HTC Fleet: Lending. Ready for jobs."},
		{"paused by you, with a note", View{Glance: &glance.Glance{Service: fleet, Connected: true, State: glance.Paused,
			Reason: "Paused by you.", PausedBy: glance.PausedByYou, Note: "The fleet cannot be reached at the moment."}},
			[]string{"*Connected to fleet.example.org", "Paused: Paused by you.", "The fleet cannot be reached at the moment.", "-",
				"!Resume lending"},
			glance.Paused, "HTC Fleet: Paused. Paused by you."},
		{"paused by an administrator", View{Glance: &glance.Glance{Service: fleet, Connected: true, State: glance.Paused,
			Reason: "Paused by an administrator.", PausedBy: glance.PausedByAdministrator}},
			[]string{"*Connected to fleet.example.org", "Paused: Paused by an administrator.", "-"},
			glance.Paused, "HTC Fleet: Paused. Paused by an administrator."},
		{"switch off", View{Glance: &glance.Glance{Service: fleet, Connected: true, State: glance.Lending, Reason: "Ready for jobs.",
			SwitchOff: "Only the person at this PC's screen may pause or resume lending."}},
			[]string{"*Connected to fleet.example.org", "Lending: Ready for jobs.", "-"},
			glance.Lending, "HTC Fleet: Lending. Ready for jobs."},
		{"waiting", View{Glance: &glance.Glance{Service: fleet, State: glance.Waiting, Reason: "Waiting for staff to approve this machine."}},
			[]string{"*Waiting for approval", "Waiting for staff to approve this machine.", "-"},
			glance.Waiting, "HTC Fleet: Waiting for approval. Waiting for staff to approve this machine."},
		{"not working, a page elsewhere", View{Glance: &glance.Glance{Service: fleet, Connected: true, State: glance.NotWorking,
			Reason: "The distribution is not running.", MachinePage: "https://elsewhere.example.org/machines/h1"}},
			[]string{"*Connected to fleet.example.org", "Not working: The distribution is not running.", "-", "!Pause lending"},
			glance.NotWorking, "HTC Fleet: Not working. The distribution is not running."},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.v.OpenAtSignIn = true
			if got, want := texts(Menu(c.v)), slices.Concat(c.want, tail); !slices.Equal(got, want) {
				t.Errorf("menu\n got %q\nwant %q", got, want)
			}
			if got := State(c.v); got != c.state {
				t.Errorf("state %q", got)
			}
			if got := Tooltip(c.v); got != c.tip {
				t.Errorf("tooltip %q", got)
			}
		})
	}
	if got := texts(Menu(View{NotRunning: true})); got[len(got)-2] != "[ ] Open at sign-in" {
		t.Errorf("opted out: %q", got)
	}
}

func TestMachinePage(t *testing.T) {
	for _, c := range []struct {
		service, page, want string
	}{
		{"https://fleet.test", "https://fleet.test/machines/h1", "https://fleet.test/machines/h1"},
		{"https://fleet.test/", "https://fleet.test/machines/h1", "https://fleet.test/machines/h1"},
		{"https://fleet.test/sub", "https://fleet.test/sub/machines/h1", "https://fleet.test/sub/machines/h1"},
		{"https://fleet.test", "https://fleet.test.example.org/machines/h1", ""},
		{"https://fleet.test", "http://fleet.test/machines/h1", ""},
		{"http://fleet.test", "http://fleet.test/machines/h1", ""},
		{"https://fleet.test", "https://user@fleet.test/machines/h1", ""},
		{"https://fleet.test", "", ""},
		{"", "https://fleet.test/machines/h1", ""},
		{"https://fleet.test", "file:///C:/Windows", ""},
	} {
		if got := MachinePage(&glance.Glance{Service: c.service, MachinePage: c.page}); got != c.want {
			t.Errorf("MachinePage(%q, %q) = %q", c.service, c.page, got)
		}
	}
}

func TestWrap(t *testing.T) {
	long := "Importing the distribution failed: WSL is not installed for every account on this PC. WSL said: Error code: Wsl/E_ACCESSDENIED"
	lines := wrap(long)
	if len(lines) < 2 || strings.Join(lines, " ") != long {
		t.Errorf("%q", lines)
	}
	for _, l := range lines {
		if len([]rune(l)) > maxLine {
			t.Errorf("a line of %d", len([]rune(l)))
		}
	}
	if got := wrap(strings.Repeat("x", 100)); len(got) != 2 || len(got[0]) != maxLine {
		t.Errorf("without spaces: %q", got)
	}
	if got := wrap(""); len(got) != 1 || got[0] != "" {
		t.Errorf("empty: %q", got)
	}
}

func TestTooltipLength(t *testing.T) {
	g := &glance.Glance{State: glance.NotWorking, Reason: strings.Repeat("🙂 a long reason ", 20)}
	tip := Tooltip(View{Glance: g})
	if n := len(utf16.Encode([]rune(tip))); n > maxTip || !strings.HasSuffix(tip, "…") {
		t.Errorf("%d units: %q", n, tip)
	}
}

func TestFailure(t *testing.T) {
	for _, c := range []struct {
		lines []string
		exit  int
		want  string
	}{
		{[]string{"htc-zygote: an administrator paused this machine, and only an administrator can resume it"}, 1,
			"An administrator paused this machine, and only an administrator can resume it."},
		{[]string{"only the person at this PC's screen may pause or resume lending"}, 2,
			"Only the person at this PC's screen may pause or resume lending."},
		{[]string{"first", "the distribution is not running", ""}, 1, "The distribution is not running."},
		{nil, 3, "It ended with status 3."},
	} {
		if got := Failure(c.lines, c.exit); got != c.want {
			t.Errorf("Failure(%q) = %q", c.lines, got)
		}
	}
	if got := MenuText("R&D"); got != "R&&D" {
		t.Errorf("%q", got)
	}
}

func TestIconIDs(t *testing.T) {
	seen := map[uint16]string{}
	for _, f := range IconFiles() {
		if seen[f.ID] != "" {
			t.Errorf("%s and %s are both %d", seen[f.ID], f.Name, f.ID)
		}
		seen[f.ID] = f.Name
	}
	if len(seen) != 1+2*len(States) {
		t.Errorf("%d icons", len(seen))
	}
	if IconID("unknown", false) != IconID(glance.NotConnected, false) || IconID(glance.Lending, true) == IconID(glance.Lending, false) {
		t.Error("IconID")
	}
	for _, s := range States {
		if seen[IconID(s, true)] != s+"-light.ico" || seen[IconID(s, false)] != s+"-dark.ico" {
			t.Errorf("%s: %q %q", s, seen[IconID(s, true)], seen[IconID(s, false)])
		}
	}
}
