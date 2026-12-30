// Package glance is how a machine stands, in a few plain words, for the
// person at its screen: what htc-zygote's console socket answers on a Mac,
// and the htc-wsl service's glance command on a Windows PC.
package glance

import "time"

// The states of a Glance.
const (
	Lending      = "lending"
	Paused       = "paused"
	NotWorking   = "not-working"
	NotConnected = "not-connected"
	Waiting      = "waiting" // for staff to approve the machine
)

// Who made the owner's pause, as a Glance says.
const (
	PausedByYou           = "you"
	PausedByOther         = "another-user" // at the screen
	PausedByAdministrator = "administrator"
)

// Glance is how the machine stands, for the person who asks.
type Glance struct {
	Service     string `json:"service,omitempty"`
	Connected   bool   `json:"connected"`
	State       string `json:"state"`
	Reason      string `json:"reason"`
	Note        string `json:"note,omitempty"` // something wrong that does not stop the work
	MachinePage string `json:"machine_page,omitempty"`
	// EnrolledElsewhere is the service that the machine is connected to
	// while Service has yet to say that it knows the machine.
	EnrolledElsewhere string `json:"enrolled_elsewhere,omitempty"`
	// WaitsAt is the service whose staff the machine waits for, if it
	// waits.
	WaitsAt string `json:"waits_at,omitempty"`
	// PausedBy says who made the owner's pause, if there is one:
	// PausedByYou, PausedByOther or PausedByAdministrator.
	PausedBy string `json:"paused_by,omitempty"`
	// Connecting is the enrollment that root started for this user, if
	// there is one.
	Connecting *Connecting `json:"connecting,omitempty"`
	// SwitchOff, which the htc-wsl service sets, says why the person who
	// asked may not pause or resume the machine now.
	SwitchOff string `json:"switch_off,omitempty"`
	// ScreenPauser is the account at the screen that made the owner's
	// pause, when root named it. Only root's glance, without an account of
	// its own, has it: the htc-wsl service asks once for everybody and
	// answers each person with For.
	ScreenPauser string `json:"screen_pauser,omitempty"`
}

// PausedReasons are the reasons of a paused machine, by PausedBy.
var PausedReasons = map[string]string{
	PausedByAdministrator: "Paused by an administrator.",
	PausedByYou:           "Paused by you.",
	PausedByOther:         "Paused by another user of this machine.",
}

// For is root's glance as the account named name sees it: its own pause is
// PausedByYou. It names no account at the screen.
func (g Glance) For(name string) Glance {
	if g.State == Paused && g.PausedBy == PausedByOther && name != "" && g.ScreenPauser == name {
		g.PausedBy, g.Reason = PausedByYou, PausedReasons[PausedByYou]
	}
	g.ScreenPauser = ""
	return g
}

// Connecting is where an enrollment that runs on its own stands.
type Connecting struct {
	Code    string    `json:"code,omitempty"`
	Link    string    `json:"link,omitempty"` // where to enter the code
	Expires time.Time `json:"expires,omitzero"`
	// AcceptedBy is set once the owner accepted the machine and staff have
	// to approve it.
	AcceptedBy string `json:"accepted_by,omitempty"`
	Note       string `json:"note,omitempty"`
	Failed     string `json:"failed,omitempty"`
	Done       bool   `json:"done,omitempty"`
}
