package htcep

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SpaceClass is the inside of a regular expression's character class that
// matches white space: what Unicode calls white space, and the ASCII
// separators \x1c to \x1f.
const SpaceClass = `\t\n\v\f\r \x1c-\x1f\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

// IsSpace is whether a character is white space, as SpaceClass has it.
func IsSpace(r rune) bool { return unicode.IsSpace(r) || 0x1c <= r && r <= 0x1f }

// Fields are the words of a text, between white space.
func Fields(s string) []string { return strings.FieldsFunc(s, IsSpace) }

// TrimSpace is a text without the white space around it.
func TrimSpace(s string) string { return strings.TrimFunc(s, IsSpace) }

// Quote is a text as messages quote it: in single quotes, or in double
// quotes if it has single quotes and no double ones, with a backslash before
// the quote and the backslash, and escapes for what cannot be printed. Each
// byte that is not part of UTF-8 is shown as \udcXX.
func Quote(s string) string {
	q := byte('\'')
	if strings.IndexByte(s, '\'') >= 0 && strings.IndexByte(s, '"') < 0 {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n <= 1 {
			fmt.Fprintf(&b, `\udc%02x`, s[i])
			i++
			continue
		}
		i += n
		switch {
		case r == rune(q) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < ' ' || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < 0x7f || unicode.IsPrint(r):
			b.WriteRune(r)
		case r <= 0xff:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// QuoteList is a list of texts as messages show it: [], or each quoted
// between brackets and separated by commas.
func QuoteList(list []string) string {
	quoted := make([]string, len(list))
	for i, s := range list {
		quoted[i] = Quote(s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// Prefix is at most the first n characters of a text, a byte that is not
// part of UTF-8 counting as one.
func Prefix(s string, n int) string {
	i := 0
	for ; n > 0 && i < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return s[:i]
}

// CheckFresh is Fresh, with an error if the Time line is not a number.
func CheckFresh(text string, limit float64) (bool, error) {
	m := timeLine.FindStringSubmatch(text)
	if m == nil {
		return false, nil
	}
	t, err := strconv.ParseFloat(m[1], 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return false, fmt.Errorf("could not convert string to float: %s", Quote(m[1]))
	}
	now := Uptime()
	return 0 <= now-t && now-t < limit, nil
}

// CheckBlockedNetworks is BlockedNetworks, with an error if the guard's
// report is fresh but has a time or a network that cannot be read.
func CheckBlockedNetworks() ([]netip.Prefix, bool, error) {
	report, _ := Read(Guard)
	return checkBlocked(report, CheckFresh)
}

func checkBlocked(report string, fresh func(string, float64) (bool, error)) ([]netip.Prefix, bool, error) {
	ok, err := fresh(report, 15)
	if err != nil || !ok {
		return nil, false, err
	}
	m := blockedLine.FindStringSubmatch(report)
	if m == nil {
		return nil, false, nil
	}
	nets, err := CheckNets(m[1])
	if err != nil {
		return nil, false, err
	}
	return nets, true, nil
}

// CheckNets is Nets, with an error that quotes the network it cannot read.
func CheckNets(text string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for n := range strings.SplitSeq(text, ",") {
		if n == "" {
			continue
		}
		p, err := Net(n)
		if err != nil {
			return nil, fmt.Errorf("%s does not appear to be an IPv4 or IPv6 network", Quote(n))
		}
		out = append(out, p)
	}
	return out, nil
}

// Whole is a regular expression that matches only the whole of a text.
func Whole(pattern string) *regexp.Regexp {
	return regexp.MustCompile(`^(?:` + pattern + `)$`)
}

// Lower is a text in lower case, as attribute names are compared. İ
// becomes i with a combining dot above. Bytes that are not UTF-8 stay.
func Lower(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n <= 1:
			b.WriteByte(s[i])
		case r == 'İ':
			b.WriteString("i\u0307")
		default:
			b.WriteRune(unicode.ToLower(r))
		}
		i += n
	}
	return b.String()
}
