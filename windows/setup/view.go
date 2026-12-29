package setup

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// stage is how far "htc-wsl connect" has come.
type stage int

const (
	stageWaiting   stage = iota // for the distribution
	stageCode                   // for the person to sign in and check the code
	stageApproval               // for staff to approve the PC
	stageConnected              // the end, when it worked
	stageFailed                 // the end, when it did not
)

// view is what the window of "htc-wsl connect -window" shows. The work
// tells it what happens, from any goroutine; the window asks it for the page
// to show.
type view struct {
	mu      sync.Mutex
	fleetd  string
	start   time.Time
	stage   stage
	doing   string
	problem string

	wantCode bool
	code     string
	address  string
	expires  string
	notes    []string // enroll's lines that are not the code, since the code
	output   []string // all of enroll's lines
	enrolled bool
	accepted bool
	browser  string // why the browser did not open

	failure string
	details []string
}

func newView(fleetd string, start time.Time) *view {
	return &view{fleetd: fleetd, start: start, doing: "Starting the htc-wsl service."}
}

// setFleet sets the fleet's address, under which enroll's address must be.
func (v *view) setFleet(fleetd string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.fleetd = fleetd
}

// step is what the Waiter hears after each look.
func (v *view) step(doing, problem string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.doing, v.problem = doing, problem
}

// line takes a line of "htc-wsl enroll". It returns the fleet's address
// the first time the line is that address.
func (v *view) line(l string) (open string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	t := strings.TrimSpace(l)
	if t == "" {
		return ""
	}
	v.output = append(v.output, t)
	if v.stage == stageWaiting {
		v.stage = stageCode
	}
	switch a, isAddress := Address(l, v.fleetd); {
	case isAddress:
		if v.address == "" {
			open = a
		}
		v.address = a
	case v.wantCode:
		v.code, v.wantCode, v.notes = t, false, nil
	case strings.HasPrefix(t, "To connect this machine, open this address"):
	case strings.HasPrefix(t, "Sign in there and check that it shows this code"):
		v.wantCode = true
	case strings.HasPrefix(t, "Waiting. The code is good for"):
		v.expires = strings.TrimPrefix(t, "Waiting. ")
	case strings.HasPrefix(t, "Accepted by "):
		v.accepted, v.stage, v.notes = true, stageApproval, []string{t}
	case t == "This machine is enrolled.":
		v.enrolled = true
	default:
		v.notes = append(v.notes, t)
	}
	return open
}

// browserFailed says that the browser did not open.
func (v *view) browserFailed(err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.browser = err.Error()
}

// connected ends it: the PC was enrolled already.
func (v *view) connected() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.stage, v.enrolled = stageConnected, true
}

// ended ends it with how "htc-wsl enroll" ended.
func (v *view) ended(code int, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case err != nil:
		v.stage, v.failure, v.details = stageFailed, err.Error(), v.output
	case code != 0:
		v.stage, v.details = stageFailed, v.output
		v.failure = fmt.Sprintf("htc-wsl enroll failed with %d.", code)
		if n := len(v.output); n > 0 {
			v.failure = v.output[n-1]
		}
	default:
		v.stage = stageConnected
	}
}

// failed ends it with why, and what to send for help.
func (v *view) failed(why string, details []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.stage, v.failure, v.details = stageFailed, why, details
}

// page is what the window shows.
type page struct {
	stage       stage
	instruction string // the main instruction, in large type
	content     string
	footer      string
	details     string // behind "Show details"
	progress    bool   // a marquee
	open        bool   // the button that opens the fleet's page
	copyDetails bool   // the button that copies the details
}

// page returns what the window shows at now.
func (v *view) page(now time.Time) page {
	v.mu.Lock()
	defer v.mu.Unlock()
	p := page{stage: v.stage}
	switch v.stage {
	case stageWaiting:
		p.instruction = "Getting this PC ready"
		p.content = fmt.Sprintf("Waiting for the distribution to start. The first time takes a few minutes.\n\n%s (%s)",
			strings.TrimSuffix(v.doing, "."), elapsed(now.Sub(v.start)))
		if v.problem != "" {
			p.content += "\nProblem, trying again: " + v.problem
		}
		p.progress = true
	case stageCode:
		switch {
		case v.code == "":
			p.instruction = "Connecting this PC to its fleet"
			p.content = "Asking the fleet for a code."
		case v.browser == "" && v.address != "":
			p.instruction = "Your code: " + v.code
			p.content = "The fleet's page is open in your browser. Sign in there and check that it shows this code."
		default:
			p.instruction = "Your code: " + v.code
			p.content = "Open the fleet's page, sign in there and check that it shows this code."
		}
		if v.code != "" && v.expires != "" {
			p.content += " " + v.expires
		}
		if len(v.notes) > 0 {
			p.content += "\n\n" + v.notes[len(v.notes)-1]
		}
		if v.address != "" {
			p.footer = "On another device, open " + v.address
			p.open = true
		}
		p.progress = true
	case stageApproval:
		p.instruction = "Waiting for staff to approve this PC"
		p.content = strings.Join(v.notes, "\n")
		p.progress = true
	case stageConnected:
		p.instruction = "This PC is connected to its fleet"
		if !v.enrolled && v.accepted {
			p.instruction = "This PC waits for staff to approve it"
			p.content = strings.Join(v.notes, "\n")
		}
	case stageFailed:
		p.instruction = "This PC is not connected"
		p.content = v.failure
		p.details = strings.Join(v.details, "\n")
		p.copyDetails = p.details != ""
		if v.fleetd != "" {
			p.footer = "For help, send the details to the people who run " + v.fleetd + "."
		}
	}
	return p
}

// text is the page as plain text, to copy.
func (p page) text() string {
	parts := []string{p.instruction}
	for _, s := range []string{p.content, p.details, p.footer} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

// addressNow returns the fleet's page, once enroll has said it.
func (v *view) addressNow() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.address
}

// windowsLines ends each line with CR LF, for the clipboard.
func windowsLines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}
