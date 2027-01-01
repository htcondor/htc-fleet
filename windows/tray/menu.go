// Package tray is htc-fleet-tray, the icon in Windows' notification area
// that shows how the PC lends its time, and what the person at the screen
// may do about it, as the Mac's menu bar app does. The menu, the icon and the
// tooltip are worked out here from what the htc-wsl service answers; the
// Windows side draws them.
package tray

import (
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/internal/glance"
)

// SignInArg is the argument with which Windows starts the tray at sign-in,
// from the Run key that the installer writes. Started so, the tray ends at
// once for a person who turned Open at sign-in off.
const SignInArg = "-signin"

// Action is what a menu item does.
type Action int

// The actions.
const (
	None Action = iota // a line of text
	OpenPage
	Pause
	Resume
	Connect
	OpenAtSignIn
	Quit
)

// Item is a line of the menu.
type Item struct {
	Text      string
	Action    Action
	Bold      bool
	Checked   bool
	Separator bool
}

// View is what the tray knows: the service's last answer, or why there is
// none, and the person's choice to open the tray at sign-in.
type View struct {
	Glance *glance.Glance
	// NotRunning is set when the htc-wsl service is not running.
	NotRunning bool
	// Problem is why the service could not be asked, if it could not.
	Problem      string
	OpenAtSignIn bool
}

// maxLine is the longest line of text in the menu, in characters; a longer
// one goes on several lines.
const maxLine = 64

// Menu is the menu for v.
func Menu(v View) []Item {
	var out []Item
	line := func(text string, bold bool) {
		for _, l := range wrap(text) {
			out = append(out, Item{Text: l, Bold: bold})
			bold = false
		}
	}
	action := func(text string, a Action) { out = append(out, Item{Text: text, Action: a}) }
	separator := func() { out = append(out, Item{Separator: true}) }
	g := v.Glance
	switch {
	case g != nil:
		if g.Connected {
			line("Connected to "+hostOf(g.Service), true)
			line(g.Title()+": "+g.Reason, false)
		} else {
			line(g.Title(), true)
			line(g.Reason, false)
		}
		if g.Note != "" {
			line(g.Note, false)
		}
	case v.NotRunning:
		line("Not connected", true)
		line("The service that lends this PC is not running.", false)
	default:
		line("Cannot tell how this PC is", true)
		line(v.Problem, false)
	}
	separator()
	// Without an answer, the PC may well be connected.
	if g == nil && v.NotRunning || g != nil && g.OffersConnect() {
		action("Connect this PC…", Connect)
	}
	if g != nil {
		switch g.OfferedSwitch() {
		case glance.SwitchPause:
			action("Pause lending", Pause)
		case glance.SwitchResume:
			action("Resume lending", Resume)
		case glance.SwitchNone:
		}
		if MachinePage(g) != "" {
			action("Open machine page", OpenPage)
		}
	}
	separator()
	out = append(out, Item{Text: "Open at sign-in", Action: OpenAtSignIn, Checked: v.OpenAtSignIn})
	action("Quit HTC Fleet", Quit)
	return out
}

// State is the state whose icon the tray shows.
func State(v View) string {
	if v.Glance == nil {
		return glance.NotConnected
	}
	return v.Glance.State
}

// maxTip is the most characters of a tooltip: NOTIFYICONDATA's szTip holds
// 128 UTF-16 units with the final zero.
const maxTip = 127

// Tooltip is the icon's tooltip.
func Tooltip(v View) string {
	tip := "HTC Fleet: not connected"
	switch {
	case v.Glance != nil:
		tip = "HTC Fleet: " + v.Glance.Title() + ". " + v.Glance.Reason
	case !v.NotRunning && v.Problem != "":
		tip = "HTC Fleet: cannot tell how this PC is"
	}
	return cutUTF16(tip, maxTip)
}

// MachinePage is the machine's page, if it is one that may be opened: https,
// under the fleet's address.
func MachinePage(g *glance.Glance) string {
	page, err := url.Parse(g.MachinePage)
	if err != nil || page.Scheme != "https" || page.Host == "" || page.User != nil {
		return ""
	}
	fleet := strings.TrimRight(g.Service, "/")
	if f, err := url.Parse(fleet); err != nil || f.Scheme != "https" || f.Host == "" {
		return ""
	}
	if !strings.HasPrefix(g.MachinePage, fleet+"/") {
		return ""
	}
	return g.MachinePage
}

// hostOf is the host of an address, to name a fleet in a few words.
func hostOf(address string) string {
	if u, err := url.Parse(address); err == nil && u.Host != "" {
		return u.Host
	}
	return address
}

// Failure is what to show of a command that did not work, from what it
// printed.
func Failure(lines []string, exit int) string {
	text := ""
	for i := len(lines) - 1; i >= 0 && text == ""; i-- {
		text = strings.TrimSpace(lines[i])
	}
	text = strings.TrimPrefix(text, "htc-zygote: ")
	if text == "" {
		return "It ended with status " + strconv.Itoa(exit) + "."
	}
	r, size := utf8.DecodeRuneInString(text)
	text = strings.ToUpper(string(r)) + text[size:]
	if !strings.HasSuffix(text, ".") {
		text += "."
	}
	return text
}

// wrap breaks text into lines of at most maxLine characters, at spaces
// where it can.
func wrap(text string) []string {
	const n = maxLine
	var out []string
	for utf8.RuneCountInString(text) > n {
		r := []rune(text)
		cut := n
		for i := n; i > n/2; i-- {
			if r[i] == ' ' {
				cut = i
				break
			}
		}
		out = append(out, strings.TrimRight(string(r[:cut]), " "))
		text = strings.TrimLeft(string(r[cut:]), " ")
	}
	if text != "" || len(out) == 0 {
		out = append(out, text)
	}
	return out
}

// cutUTF16 cuts s to at most n UTF-16 units, with "…" in place of what it
// leaves out.
func cutUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r > 0xffff {
			w = 2
		}
		if units+w > n {
			return cutUTF16(s[:i], n-1) + "…"
		}
		units += w
	}
	return s
}

// MenuText is an item's text as a menu shows it: an ampersand marks the
// key of an item, so the text's own are doubled.
func MenuText(s string) string { return strings.ReplaceAll(s, "&", "&&") }
