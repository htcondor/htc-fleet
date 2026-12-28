package setup

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"
)

// enrollText is what "htc-wsl enroll" writes, from htc-zygote.
const enrollText = `
To connect this machine, open this address in a browser, on any device:

    https://fleet.example.org/authorize?user_code=MFTG-CBWW

Sign in there and check that it shows this code:

    MFTG-CBWW

Waiting. The code is good for 15 minutes.
`

func feed(v *view, text string) []string {
	var opened []string
	for l := range strings.SplitSeq(text, "\n") {
		if a := v.line(l); a != "" {
			opened = append(opened, a)
		}
	}
	return opened
}

func TestViewWaiting(t *testing.T) {
	start := time.Unix(0, 0)
	v := newView("", start)
	v.setFleet("https://fleet.example.org")
	p := v.page(start.Add(8 * time.Second))
	if p.stage != stageWaiting || !p.progress || p.open || p.instruction != "Getting this PC ready" {
		t.Errorf("%+v", p)
	}
	if !strings.HasSuffix(p.content, "\n\nStarting the htc-wsl service (8 s)") {
		t.Errorf("content %q", p.content)
	}
	v.step("Starting the distribution again, for its settings.", "no disk")
	p = v.page(start.Add(75 * time.Second))
	if !strings.HasSuffix(p.content, "Starting the distribution again, for its settings (1 min 15 s)\nProblem, trying again: no disk") {
		t.Errorf("content %q", p.content)
	}
	v.step("Starting htc-zygote in the distribution.", "")
	if p = v.page(start); strings.Contains(p.content, "Problem") {
		t.Errorf("an old problem: %q", p.content)
	}
}

func TestViewCode(t *testing.T) {
	v := newView("https://fleet.example.org", time.Unix(0, 0))
	opened := feed(v, enrollText)
	if strings.Join(opened, " ") != "https://fleet.example.org/authorize?user_code=MFTG-CBWW" {
		t.Errorf("opened %q", opened)
	}
	p := v.page(time.Unix(0, 0))
	if p.stage != stageCode || p.instruction != "Your code: MFTG-CBWW" || !p.open || !p.progress {
		t.Errorf("%+v", p)
	}
	if p.content != "The fleet's page is open in your browser. Sign in there and check that it shows this code. The code is good for 15 minutes." {
		t.Errorf("content %q", p.content)
	}
	if p.footer != "On another device, open https://fleet.example.org/authorize?user_code=MFTG-CBWW" {
		t.Errorf("footer %q", p.footer)
	}
	if v.addressNow() != "https://fleet.example.org/authorize?user_code=MFTG-CBWW" {
		t.Errorf("address %q", v.addressNow())
	}

	// The same address again opens nothing more.
	if a := v.line("    https://fleet.example.org/authorize?user_code=MFTG-CBWW"); a != "" {
		t.Errorf("opened again: %q", a)
	}
	// Other lines show under the code.
	v.line("Trying again in 10 s: the fleet does not answer.")
	if p = v.page(time.Unix(0, 0)); !strings.HasSuffix(p.content, "\n\nTrying again in 10 s: the fleet does not answer.") {
		t.Errorf("content %q", p.content)
	}
	v.browserFailed(errors.New("no shell"))
	if p = v.page(time.Unix(0, 0)); !strings.HasPrefix(p.content, "Open the fleet's page, sign in there") {
		t.Errorf("content without a browser %q", p.content)
	}
}

func TestViewBeforeTheCode(t *testing.T) {
	v := newView("https://fleet.example.org", time.Unix(0, 0))
	v.line("Trying again in 10 s: the fleet does not answer.")
	p := v.page(time.Unix(0, 0))
	if p.stage != stageCode || p.instruction != "Connecting this PC to its fleet" || p.open ||
		p.content != "Asking the fleet for a code.\n\nTrying again in 10 s: the fleet does not answer." {
		t.Errorf("%+v", p)
	}
}

func TestViewAddressNotUnderTheFleet(t *testing.T) {
	v := newView("https://fleet.example.org", time.Unix(0, 0))
	opened := feed(v, strings.ReplaceAll(enrollText, "fleet.example.org", "fleet.example.org.evil.example"))
	p := v.page(time.Unix(0, 0))
	if len(opened) != 0 || p.open || p.footer != "" {
		t.Errorf("opened %q, %+v", opened, p)
	}
}

func TestViewEnd(t *testing.T) {
	v := newView("https://fleet.example.org", time.Unix(0, 0))
	feed(v, enrollText+"This machine is enrolled.\n")
	v.ended(0, nil)
	p := v.page(time.Unix(0, 0))
	if p.stage != stageConnected || p.instruction != "This PC is connected to its fleet" || p.progress || p.open {
		t.Errorf("%+v", p)
	}

	v = newView("https://fleet.example.org", time.Unix(0, 0))
	feed(v, enrollText+"Accepted by alice@example.org. Waiting for staff to approve it.\n"+
		"They have until Jan  2 15:04. This may be closed: the machine goes on waiting.\n")
	p = v.page(time.Unix(0, 0))
	if p.stage != stageApproval || p.instruction != "Waiting for staff to approve this PC" || !p.progress {
		t.Errorf("%+v", p)
	}
	if !strings.HasPrefix(p.content, "Accepted by alice@example.org.") || !strings.Contains(p.content, "\nThey have until") {
		t.Errorf("content %q", p.content)
	}
	v.ended(0, nil)
	if p = v.page(time.Unix(0, 0)); p.stage != stageConnected || p.instruction != "This PC waits for staff to approve it" {
		t.Errorf("%+v", p)
	}

	v = newView("", time.Unix(0, 0))
	v.connected()
	if p = v.page(time.Unix(0, 0)); p.stage != stageConnected || p.instruction != "This PC is connected to its fleet" {
		t.Errorf("%+v", p)
	}
}

func TestViewFailed(t *testing.T) {
	v := newView("https://fleet.example.org", time.Unix(0, 0))
	feed(v, enrollText+"htc-zygote: the code expired. To try again: sudo htc-zygote enroll\n")
	v.ended(1, nil)
	p := v.page(time.Unix(0, 0))
	if p.stage != stageFailed || p.content != "htc-zygote: the code expired. To try again: sudo htc-zygote enroll" || !p.copyDetails {
		t.Errorf("%+v", p)
	}
	if !strings.Contains(p.details, "MFTG-CBWW") || p.footer != "For help, send the details to the people who run https://fleet.example.org." {
		t.Errorf("details %q, footer %q", p.details, p.footer)
	}

	v = newView("https://fleet.example.org", time.Unix(0, 0))
	v.ended(0, errors.New("the service: EOF"))
	if p = v.page(time.Unix(0, 0)); p.stage != stageFailed || p.content != "the service: EOF" || p.copyDetails {
		t.Errorf("%+v", p)
	}

	v = newView("", time.Unix(0, 0))
	v.failed("the distribution did not start: no disk", []string{"What htc-wsl says:", "  Distribution: not running"})
	p = v.page(time.Unix(0, 0))
	if p.instruction != "This PC is not connected" || p.details != "What htc-wsl says:\n  Distribution: not running" || p.footer != "" {
		t.Errorf("%+v", p)
	}
	want := "This PC is not connected\n\nthe distribution did not start: no disk\n\nWhat htc-wsl says:\n  Distribution: not running"
	if p.text() != want {
		t.Errorf("text %q", p.text())
	}
	if got := windowsLines("a\nb\r\nc"); got != "a\r\nb\r\nc" {
		t.Errorf("windowsLines %q", got)
	}
}

func TestBrowsable(t *testing.T) {
	for _, good := range []string{
		"https://fleet.example.org/authorize?user_code=MFTG-CBWW",
		"https://fleet.example.org:8443/a/authorize?user_code=A&x=%41",
	} {
		if err := browsable(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
	for _, bad := range []string{
		"", "http://fleet.example.org/", "file:///C:/Windows", "https:///x", "https://u@fleet.example.org/",
		"https://fleet.example.org/a b", `https://fleet.example.org/"x`, "https://fleet.example.org/\tx",
		"https://fleet.example.org/x|y", "https://fleet.example.org/é", "HTTPS://fleet.example.org/",
	} {
		if err := browsable(bad); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}

func TestTaskDialogConfig(t *testing.T) {
	c := taskDialogConfig{parent: 1, instance: 2, flags: 3, commonButtons: 4, title: 5, mainIcon: 6, instruction: 7,
		content: 8, numButtons: 9, buttons: 10, defaultButton: 11, expandedInformation: 12, expandedControlText: 13,
		collapsedControlText: 14, footer: 15, callback: 16, callbackData: 17}
	b := c.bytes()
	if len(b) != 160 {
		t.Fatalf("%d bytes", len(b))
	}
	le := binary.LittleEndian
	// The offsets of commctrl.h's TASKDIALOGCONFIG on 64-bit Windows.
	for at, want := range map[int]uint64{4: 1, 12: 2, 28: 5, 36: 6, 44: 7, 52: 8, 64: 10, 100: 12, 108: 13, 116: 14,
		132: 15, 140: 16, 148: 17} {
		if got := le.Uint64(b[at:]); got != want {
			t.Errorf("at %d: %d, not %d", at, got, want)
		}
	}
	for at, want := range map[int]uint32{0: 160, 20: 3, 24: 4, 60: 9, 72: 11, 76: 0, 92: 0, 156: 0} {
		if got := le.Uint32(b[at:]); got != want {
			t.Errorf("at %d: %d, not %d", at, got, want)
		}
	}
	buttons := taskDialogButtons([]int32{100, 101}, []uintptr{0x1234, 0x5678})
	if len(buttons) != 24 || le.Uint32(buttons[12:]) != 101 || le.Uint64(buttons[16:]) != 0x5678 {
		t.Errorf("buttons %x", buttons)
	}
}
