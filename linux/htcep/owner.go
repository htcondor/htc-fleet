package htcep

import (
	"errors"
	"math"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ReadText is the text of a file, and whether it could be read: a file that
// is not UTF-8 cannot. Line ends of \r\n and \r read as \n.
func ReadText(path string) (string, bool) {
	b, err := os.ReadFile(path) //nolint:gosec // the programs read the files they name
	if err != nil || !utf8.Valid(b) {
		return "", false
	}
	s := string(b)
	if strings.Contains(s, "\r") {
		s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	}
	return s, true
}

// lineBreak is whether r ends a line of text: \n, \r, \v, \f, the
// separators \x1c to \x1e, NEL, and the Unicode line and paragraph
// separators.
func lineBreak(r rune) bool {
	switch r {
	case '\n', '\r', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
		return true
	}
	return false
}

// SplitLines are the lines of a text, without their ends. \r\n is one line
// end, as are each of the others that lineBreak names. A last line end
// starts no line.
func SplitLines(s string) []string {
	var out []string
	for len(s) > 0 {
		i := strings.IndexFunc(s, lineBreak)
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i])
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == '\r' && strings.HasPrefix(s[i+n:], "\n") {
			n++
		}
		s = s[i+n:]
	}
	return out
}

// space is whether r is white space around a number.
func space(r rune) bool { return unicode.IsSpace(r) }

// digits is whether s is decimal digits, perhaps with single underscores
// between them.
func digits(s string) bool {
	if s == "" || s[0] == '_' || s[len(s)-1] == '_' {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '_':
			if s[i-1] == '_' {
				return false
			}
		case c < '0' || c > '9':
			return false
		}
	}
	return true
}

// ParseInt reads a whole number in decimal: digits with single underscores
// between them, a sign, and white space around it.
func ParseInt(s string) (int64, bool) {
	s = strings.TrimFunc(s, space)
	body := strings.TrimLeft(s, "+-")
	if len(s)-len(body) > 1 || !digits(body) {
		return 0, false
	}
	n, err := strconv.ParseInt(s[:len(s)-len(body)]+strings.ReplaceAll(body, "_", ""), 10, 64)
	return n, err == nil
}

// ParseFloat reads a decimal number: digits with single underscores between
// them, perhaps a point, an exponent, a sign, and white space around it; or
// inf, infinity or nan in any case. A number too large is infinite.
func ParseFloat(s string) (float64, bool) {
	s = strings.TrimFunc(s, space)
	sign, body := "", s
	if body != "" && (body[0] == '+' || body[0] == '-') {
		sign, body = body[:1], body[1:]
	}
	switch strings.ToLower(body) {
	case "inf", "infinity":
		if sign == "-" {
			return math.Inf(-1), true
		}
		return math.Inf(1), true
	case "nan":
		return math.NaN(), true
	}
	mantissa, exponent := body, ""
	if i := strings.IndexAny(body, "eE"); i >= 0 {
		mantissa, exponent = body[:i], body[i+1:]
		e := strings.TrimLeft(exponent, "+-")
		if len(exponent)-len(e) > 1 || !digits(e) {
			return 0, false
		}
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	if whole == "" && fraction == "" || whole != "" && !digits(whole) || fraction != "" && !digits(fraction) {
		return 0, false
	}
	f, err := strconv.ParseFloat(sign+strings.ReplaceAll(body, "_", ""), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	return f, true
}

// FormatFloat writes a number in the fewest digits that read as it again,
// with a point: in full from 0.0001 to below 1e16, else with an exponent;
// inf, -inf and nan as such.
func FormatFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	if a := math.Abs(f); f == 0 || a >= 1e-4 && a < 1e16 {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	}
	return strconv.FormatFloat(f, 'e', -1, 64)
}
