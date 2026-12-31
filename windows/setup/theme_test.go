package setup

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode"
)

// The setup program's window checks the fleet's address with Burn's
// conditions, in windows/msi/setup-theme.xml. These tests evaluate them as
// Burn does, for what they use, and hold them to CheckService.

// themeNode is an element of the theme.
type themeNode struct {
	XMLName xml.Name
	Attrs   []xml.Attr  `xml:",any,attr"`
	Text    string      `xml:",chardata"`
	Nodes   []themeNode `xml:",any"`
}

func (n *themeNode) attr(name string) string {
	for _, a := range n.Attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// installControls returns the named controls of the theme's page Install.
func installControls(t *testing.T) map[string]*themeNode {
	t.Helper()
	data, err := os.ReadFile("../msi/setup-theme.xml")
	if err != nil {
		t.Fatal(err)
	}
	var theme themeNode
	if err := xml.Unmarshal(data, &theme); err != nil {
		t.Fatal(err)
	}
	for i := range theme.Nodes {
		w := &theme.Nodes[i]
		for j := range w.Nodes {
			if p := &w.Nodes[j]; p.XMLName.Local == "Page" && p.attr("Name") == "Install" {
				named := map[string]*themeNode{}
				for k := range p.Nodes {
					if c := &p.Nodes[k]; c.attr("Name") != "" {
						named[c.attr("Name")] = c
					}
				}
				return named
			}
		}
	}
	t.Fatal("the theme has no page Install")
	return nil
}

// themeConditions are the conditions of the page Install.
type themeConditions struct {
	ready, bad string
	controls   map[string]*themeNode
}

func loadConditions(t *testing.T) themeConditions {
	t.Helper()
	c := installControls(t)
	for _, name := range []string{"SERVICE", "AddressHint", "AddressError", "Address", "ChangeButton", "InstallButton", "NextButton"} {
		if c[name] == nil {
			t.Fatalf("the page Install has no %s", name)
		}
	}
	shown := c["AddressError"].attr("VisibleCondition")
	bad, ok := strings.CutPrefix(shown, "SERVICE AND (")
	if !ok || !strings.HasSuffix(bad, ")") {
		t.Fatalf("AddressError shows on %q", shown)
	}
	bad = strings.TrimSuffix(bad, ")")
	ready := "NOT SERVICE AND FleetSetUp OR SERVICE AND NOT (" + bad + ")"
	for name, want := range map[string]string{"Address": ready, "ChangeButton": ready, "InstallButton": ready,
		"SERVICE": "NOT (" + ready + ")", "NextButton": "NOT (" + ready + ")", "AddressHint": "NOT SERVICE AND NOT FleetSetUp"} {
		if got := c[name].attr("VisibleCondition"); got != want {
			t.Errorf("%s shows on\n%s\nnot\n%s", name, got, want)
		}
	}
	return themeConditions{ready: ready, bad: bad, controls: c}
}

// text returns what a control shows: its first Text whose condition holds,
// or its Text without one.
func (tc themeConditions) text(t *testing.T, name string, vars burnVars) string {
	t.Helper()
	plain := ""
	for _, n := range tc.controls[name].Nodes {
		if n.XMLName.Local != "Text" {
			continue
		}
		cond := n.attr("Condition")
		if cond == "" {
			plain = n.Text
			continue
		}
		if burnTrue(t, cond, vars) {
			return n.Text
		}
	}
	return plain
}

// burnVars are Burn's variables; one that is not set is not in the map.
type burnVars map[string]string

func addressVars(address string, setUp bool) burnVars {
	// FleetSetUp is 0 or 1, and Burn's 0 is false, as a variable that is
	// not set is.
	v := burnVars{"SERVICE": address, "QuoteMark": `"`}
	if setUp {
		v["FleetSetUp"] = "1"
	}
	return v
}

func burnTrue(t testing.TB, cond string, vars burnVars) bool {
	t.Helper()
	b, err := burnEval(cond, vars)
	if err != nil {
		t.Fatalf("%v: %s", err, cond)
	}
	return b
}

// backstop are addresses that CheckService refuses and the window's
// conditions pass: htc-wsl prepare refuses them, after Windows asks for an
// administrator.
var backstop = map[string]bool{
	"fleet.example.org:": true, "fleet.example.org:https": true, "fléet.example.org": true,
	"https://fleet.example.org/a'b": true, "https://fleet.example.org/a`b": true, "https://[fleet.example.org": true,
}

var themeAddresses = []string{
	"https://fleet.example.org", "https://fleet.example.org/", "https://fleet.example.org:8443/a/b/", "fleet.example.org",
	"fleet.example.org/", "fleet.example.org:8443/a", "HTTPS://fleet.example.org", "Https://htc-fleet.example.org", "[2001:db8::1]:8443",
	"https://x-y.example.org/a_b~c", "http.example.org", "httpsx.example.org", "https://fleet.example.org/https:",
	"http://fleet.example.org", "HTTP://fleet.example.org", "http:fleet.example.org", "ftp://fleet.example.org", "fleet/a://b",
	"https://", "HTTPS://", "https:///a", "/a", ":8443", "https:/fleet.example.org", "https:fleet.example.org",
	"https://a@fleet.example.org", "a@fleet.example.org", "https://fleet.example.org/?a=b", "https://fleet.example.org/#x",
	`https://fleet.example.org/" /x`, `"https://fleet.example.org"`, " https://fleet.example.org", "https://fleet.example.org ",
	"https://fleet.example.org/a b", "https://fleet.example.org/a%20b", "https://fleet.example.org/a,b", "https://fleet.example.org/a+b",
	"https://fleet.example.org/a\\b", "https://fleet.example.org/<a>", "https://fleet.example.org/$(x)",
}

func TestThemeChecksTheAddress(t *testing.T) {
	tc := loadConditions(t)
	for _, address := range append(themeAddresses, slicesOf(backstop)...) {
		for _, setUp := range []bool{false, true} {
			vars := addressVars(address, setUp)
			ready := burnTrue(t, tc.ready, vars)
			normal, err := CheckService(address)
			if err == nil && strings.TrimSpace(address) != address {
				err = errors.New("the window refuses spaces, which CheckService trims")
			}
			switch {
			case ready && err != nil && !backstop[address]:
				t.Errorf("%q passes the window and not CheckService: %v", address, err)
			case !ready && err == nil:
				t.Errorf("%q passes CheckService, as %q, and not the window", address, normal)
			case ready && err == nil:
				if got := tc.addressShown(t, vars); !strings.EqualFold(got, normal) {
					t.Errorf("%q shows as %q, not %q", address, got, normal)
				}
			case !ready:
				if !burnTrue(t, "SERVICE AND ("+tc.bad+")", vars) {
					t.Errorf("%q shows no reason", address)
				}
				t.Logf("%q: %s", address, tc.text(t, "AddressError", vars))
			}
		}
	}
	for _, setUp := range []bool{false, true} {
		unset := addressVars("", setUp)
		delete(unset, "SERVICE")
		for _, vars := range []burnVars{addressVars("", setUp), unset} {
			if ready := burnTrue(t, tc.ready, vars); ready != setUp {
				t.Errorf("with no address, set up %v: ready %v", setUp, ready)
			}
			if burnTrue(t, "SERVICE AND ("+tc.bad+")", vars) {
				t.Errorf("with no address, set up %v: a reason", setUp)
			}
		}
	}
	if got := tc.text(t, "Address", addressVars("", true)); got != "Unchanged: this PC keeps its fleet." {
		t.Errorf("with no address: %q", got)
	}
	for address, want := range map[string]string{"http://a": "not http://", "ftp://a": "start with https://", "https://": "no host name",
		"/a": "no host name", "a b": "a space", "a ": "ends with a space", " a": "starts or ends"} {
		if got := tc.text(t, "AddressError", addressVars(address, false)); !strings.Contains(got, want) {
			t.Errorf("%q: %q", address, got)
		}
	}
}

// addressShown is the address that the page shows once it passes, as
// CheckService would return it but for the case of https.
func (tc themeConditions) addressShown(t *testing.T, vars burnVars) string {
	return strings.TrimRight(strings.ReplaceAll(tc.text(t, "Address", vars), "[SERVICE]", vars["SERVICE"]), "/")
}

// Burn compares strings with CompareStringW and its word sort, in which a
// hyphen and an apostrophe count for almost nothing: a condition about
// either would match the other, and every host name with a hyphen.
func TestThemeLiterals(t *testing.T) {
	tc := loadConditions(t)
	for _, lit := range burnLiterals(tc.ready) {
		if strings.ContainsAny(lit, "-'`") || strings.IndexFunc(lit, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
			t.Errorf("the conditions compare with %q", lit)
		}
	}
}

func FuzzThemePassesGoodAddresses(f *testing.F) {
	for _, a := range themeAddresses {
		f.Add(a)
	}
	f.Fuzz(func(t *testing.T, address string) {
		normal, err := CheckService(address)
		if err != nil || strings.TrimSpace(address) != address {
			return // the window refuses spaces, which CheckService trims
		}
		tc := loadConditions(t)
		vars := addressVars(address, false)
		if !burnTrue(t, tc.ready, vars) {
			t.Fatalf("%q passes CheckService, as %q, and not the window", address, normal)
		}
		if got := tc.addressShown(t, vars); !strings.EqualFold(got, normal) {
			t.Fatalf("%q shows as %q, not %q", address, got, normal)
		}
	})
}

func slicesOf(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// burnEval evaluates a condition as Burn does, for strings: a variable that
// is not set is false, and compares as not equal to anything.
func burnEval(cond string, vars burnVars) (bool, error) {
	p := &burnParser{vars: vars}
	if err := p.lex(cond); err != nil {
		return false, err
	}
	v, err := p.expr()
	if err == nil && p.i != len(p.toks) {
		err = fmt.Errorf("left over at %q", p.toks[p.i])
	}
	return v, err
}

// burnLiterals returns the quoted strings of a condition.
func burnLiterals(cond string) []string {
	p := &burnParser{}
	_ = p.lex(cond)
	var out []string
	for _, tok := range p.toks {
		if strings.HasPrefix(tok, `"`) {
			out = append(out, strings.Trim(tok, `"`))
		}
	}
	return out
}

type burnParser struct {
	vars burnVars
	toks []string
	i    int
}

func (p *burnParser) lex(s string) error {
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ':
			i++
		case c == '(' || c == ')':
			p.toks = append(p.toks, s[i:i+1])
			i++
		case c == '"':
			j := strings.IndexByte(s[i+1:], '"')
			if j < 0 {
				return errors.New("an unterminated literal")
			}
			p.toks = append(p.toks, s[i:i+j+2])
			i += j + 2
		case strings.IndexByte("~<>=", c) >= 0:
			j := i
			if c == '~' {
				j++
			}
			op := ""
			for _, o := range []string{"<=", ">=", "<>", "><", "<<", ">>", "<", ">", "="} {
				if strings.HasPrefix(s[j:], o) {
					op = o
					break
				}
			}
			if op == "" {
				return fmt.Errorf("no operator at %d", i)
			}
			p.toks = append(p.toks, s[i:j+len(op)])
			i = j + len(op)
		case c == '_' || unicode.IsLetter(rune(c)):
			j := i
			for j < len(s) && (s[j] == '_' || unicode.IsLetter(rune(s[j])) || unicode.IsDigit(rune(s[j]))) {
				j++
			}
			p.toks = append(p.toks, s[i:j])
			i = j
		default:
			return fmt.Errorf("unexpected %q at %d", c, i)
		}
	}
	return nil
}

func (p *burnParser) peek() string {
	if p.i < len(p.toks) {
		return p.toks[p.i]
	}
	return ""
}

func (p *burnParser) next() string {
	t := p.peek()
	p.i++
	return t
}

func (p *burnParser) expr() (bool, error) {
	v, err := p.and()
	for err == nil && strings.EqualFold(p.peek(), "OR") {
		p.next()
		var w bool
		w, err = p.and()
		v = v || w
	}
	return v, err
}

func (p *burnParser) and() (bool, error) {
	v, err := p.factor()
	for err == nil && strings.EqualFold(p.peek(), "AND") {
		p.next()
		var w bool
		w, err = p.factor()
		v = v && w
	}
	return v, err
}

func (p *burnParser) factor() (bool, error) {
	if strings.EqualFold(p.peek(), "NOT") {
		p.next()
		v, err := p.term()
		return !v, err
	}
	return p.term()
}

func (p *burnParser) term() (bool, error) {
	if p.peek() == "(" {
		p.next()
		v, err := p.expr()
		if err == nil && p.next() != ")" {
			err = errors.New("no )")
		}
		return v, err
	}
	left, leftSet, err := p.operand()
	if err != nil {
		return false, err
	}
	op := p.peek()
	if op == "" || strings.IndexByte("~<>=", op[0]) < 0 {
		return leftSet && left != "", nil
	}
	p.next()
	right, rightSet, err := p.operand()
	if err != nil {
		return false, err
	}
	base := strings.TrimPrefix(op, "~")
	if !leftSet || !rightSet {
		return base == "<>", nil
	}
	if base != op {
		left, right = strings.ToLower(left), strings.ToLower(right)
	}
	switch base {
	case "=":
		return left == right, nil
	case "<>":
		return left != right, nil
	case "><":
		return strings.Contains(left, right), nil
	case "<<":
		return strings.HasPrefix(left, right), nil
	case ">>":
		return strings.HasSuffix(left, right), nil
	}
	return false, fmt.Errorf("the operator %s compares strings by their order", op)
}

func (p *burnParser) operand() (string, bool, error) {
	t := p.next()
	switch {
	case strings.HasPrefix(t, `"`):
		return strings.Trim(t, `"`), true, nil
	case t != "" && (t[0] == '_' || unicode.IsLetter(rune(t[0]))):
		v, ok := p.vars[t]
		return v, ok, nil
	}
	return "", false, fmt.Errorf("no operand at %q", t)
}
