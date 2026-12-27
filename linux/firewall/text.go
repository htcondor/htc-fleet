package firewall

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// The settings, the reports and the URLs are read as Python's ipaddress,
// urllib.parse and str read them, which accept what earlier releases have
// written.

// isSpace is whether a character is white space: Unicode's, and the
// separators U+001C to U+001F.
func isSpace(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// fields splits text at white space.
func fields(s string) []string { return strings.FieldsFunc(s, isSpace) }

// asciiSpace is whether a byte is the white space that C's isspace knows.
func asciiSpace(b byte) bool { return b == ' ' || b >= '\t' && b <= '\r' }

// lines splits text at every line boundary that Unicode knows. A boundary at
// the end starts no line.
func lines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, s[start:i])
			if r == '\r' && i+1 < len(s) && s[i+1] == '\n' {
				n++
			}
			start = i + n
		}
		i += n
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// universalNewlines makes every \r\n and \r a \n.
func universalNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// quote is a string as Python's repr writes it.
func quote(s string) string {
	q := '\''
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteRune(q)
	for _, r := range s {
		switch {
		case r == q || r == '\\':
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
	b.WriteRune(q)
	return b.String()
}

// quoteBytes writes bytes as Python's repr does.
func quoteBytes(v []byte) string {
	q := byte('\'')
	if slices.Contains(v, '\'') && !slices.Contains(v, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteString("b")
	b.WriteByte(q)
	for _, c := range v {
		switch {
		case c == q || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c == '\t':
			b.WriteString(`\t`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c < ' ' || c >= 0x7f:
			fmt.Fprintf(&b, `\x%02x`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// Describe says what an error is as Python says it: "[Errno N] What" for
// the kernel's, followed by the path of a file's.
func Describe(err error) string {
	var le *os.LinkError
	var pe *os.PathError
	switch {
	case errors.As(err, &le):
		return fmt.Sprintf("%s: %s -> %s", osError(le.Err), quote(le.Old), quote(le.New))
	case errors.As(err, &pe):
		return fmt.Sprintf("%s: %s", osError(pe.Err), quote(pe.Path))
	}
	return osError(err)
}

// osError says what an error from the kernel is as "[Errno N] What".
func osError(err error) string {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return err.Error()
	}
	return fmt.Sprintf("[Errno %d] %s", int(errno), strerror(errno))
}

// strerror says what an error number means, as the C library does.
func strerror(errno syscall.Errno) string {
	text := errno.Error()
	if r, n := utf8.DecodeRuneInString(text); n > 0 {
		text = string(unicode.ToUpper(r)) + text[n:]
	}
	return text
}

// digit is the value of a decimal digit of any script.
func digit(r rune) (int, bool) {
	if r >= '0' && r <= '9' {
		return int(r - '0'), true
	}
	if r < 0x80 {
		return 0, false
	}
	for _, g := range unicode.Nd.R16 {
		if rune(g.Lo) <= r && r <= rune(g.Hi) && g.Stride == 1 {
			return int(r-rune(g.Lo)) % 10, true
		}
	}
	for _, g := range unicode.Nd.R32 {
		if rune(g.Lo) <= r && r <= rune(g.Hi) && g.Stride == 1 { // #nosec G115 -- code points
			return int(r-rune(g.Lo)) % 10, true // #nosec G115 -- code points
		}
	}
	return 0, false
}

// toASCII writes decimal digits of every script as ASCII digits and other
// white space as spaces; any other character that is not ASCII becomes '?'.
func toASCII(s string) string {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		switch d, ok := digit(r); {
		case r < 0x80:
			b = append(b, byte(r)) // #nosec G115 -- ASCII
		case isSpace(r):
			b = append(b, ' ')
		case ok:
			b = append(b, byte('0'+d)) // #nosec G115 -- a digit
		default:
			b = append(b, '?')
		}
	}
	return string(b)
}

// underscores removes the underscores between digits, and is false if one is
// anywhere else.
func underscores(s string) (string, bool) {
	if !strings.Contains(s, "_") {
		return s, true
	}
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	var b strings.Builder
	prev := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' {
			if !isDigit(prev) {
				return "", false
			}
		} else {
			if prev == '_' && !isDigit(c) {
				return "", false
			}
			b.WriteByte(c)
		}
		prev = c
	}
	return b.String(), prev != '_'
}

// trimASCII removes the white space that C's isspace knows from both ends.
func trimASCII(s string) string {
	for len(s) > 0 && asciiSpace(s[0]) {
		s = s[1:]
	}
	for len(s) > 1 && asciiSpace(s[len(s)-1]) {
		s = s[:len(s)-1]
	}
	return s
}

var decimalInt = regexp.MustCompile(`^[+-]?[0-9]+$`)

// parseInt reads a decimal integer as Python's int(s, 10) does. It is false
// for one that is not a number, and saturates at what an int64 holds.
func parseInt(s string) (int64, bool) {
	s, ok := underscores(toASCII(s))
	if !ok || strings.ContainsRune(s, 0) {
		return 0, false
	}
	s = trimASCII(s)
	if !decimalInt.MatchString(s) {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		if s[0] == '-' {
			return -1 << 63, true
		}
		return 1<<63 - 1, true
	}
	return n, true
}

var (
	decimalFloat = regexp.MustCompile(`^[+-]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]+)?$`)
	specialFloat = regexp.MustCompile(`(?i)^[+-]?(inf|infinity|nan)$`)
)

// parseFloat reads a number as Python's float(s) does.
func parseFloat(s string) (float64, bool) {
	s, ok := underscores(toASCII(s))
	if !ok || strings.ContainsRune(s, 0) {
		return 0, false
	}
	s = trimASCII(s)
	switch {
	case decimalFloat.MatchString(s):
		f, err := strconv.ParseFloat(s, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return 0, false
		}
		return f, true
	case specialFloat.MatchString(s):
		f, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(s), "+"), "-"), 64)
		if err != nil {
			return 0, false
		}
		if s[0] == '-' {
			f = -f
		}
		return f, true
	}
	return 0, false
}

// addr4 reads an IPv4 address in dotted decimal, each octet with no leading
// zero.
func addr4(s string) (netip.Addr, bool) {
	if s == "" {
		return netip.Addr{}, false
	}
	octets := strings.Split(s, ".")
	if len(octets) != 4 {
		return netip.Addr{}, false
	}
	var a [4]byte
	for i, o := range octets {
		if o == "" || len(o) > 3 || strings.Trim(o, "0123456789") != "" || o != "0" && o[0] == '0' {
			return netip.Addr{}, false
		}
		n, _ := strconv.Atoi(o)
		if n > 255 {
			return netip.Addr{}, false
		}
		a[i] = byte(n) // #nosec G115 -- at most 255
	}
	return netip.AddrFrom4(a), true
}

// addr6 reads an IPv6 address, which may name its zone after a %. The zone is
// left out of the address.
func addr6(s string) (netip.Addr, bool) {
	if strings.Contains(s, "/") {
		return netip.Addr{}, false
	}
	s, zone, scoped := strings.Cut(s, "%")
	if scoped && (zone == "" || strings.Contains(zone, "%")) {
		return netip.Addr{}, false
	}
	if s == "" || utf8.RuneCountInString(s) > 45 {
		return netip.Addr{}, false
	}
	parts := strings.SplitN(s, ":", 10)
	if len(parts) < 3 {
		return netip.Addr{}, false
	}
	if last := parts[len(parts)-1]; strings.Contains(last, ".") {
		v4, ok := addr4(last)
		if !ok {
			return netip.Addr{}, false
		}
		b := v4.As4()
		parts = append(parts[:len(parts)-1], strconv.FormatUint(uint64(b[0])<<8|uint64(b[1]), 16),
			strconv.FormatUint(uint64(b[2])<<8|uint64(b[3]), 16))
	}
	if len(parts) > 9 {
		return netip.Addr{}, false
	}
	skip := -1
	for i := 1; i < len(parts)-1; i++ {
		if parts[i] == "" {
			if skip >= 0 {
				return netip.Addr{}, false
			}
			skip = i
		}
	}
	var hi, lo, skipped int
	if skip >= 0 {
		hi, lo = skip, len(parts)-skip-1
		if parts[0] == "" {
			if hi--; hi != 0 {
				return netip.Addr{}, false
			}
		}
		if parts[len(parts)-1] == "" {
			if lo--; lo != 0 {
				return netip.Addr{}, false
			}
		}
		if skipped = 8 - (hi + lo); skipped < 1 {
			return netip.Addr{}, false
		}
	} else {
		if len(parts) != 8 || parts[0] == "" || parts[7] == "" {
			return netip.Addr{}, false
		}
		hi = 8
	}
	hextets := slices.Concat(parts[:hi], make([]string, skipped), parts[len(parts)-lo:])
	var a [16]byte
	for i, h := range hextets {
		if i >= hi && i < hi+skipped {
			continue
		}
		if h == "" || len(h) > 4 || strings.Trim(h, "0123456789abcdefABCDEF") != "" {
			return netip.Addr{}, false
		}
		n, _ := strconv.ParseUint(h, 16, 16)
		a[2*i], a[2*i+1] = byte(n>>8), byte(n) // #nosec G115 -- the bytes of 16 bits
	}
	return netip.AddrFrom16(a), true
}

// ParseAddr reads an IP address as Python's ipaddress.ip_address does.
func ParseAddr(s string) (netip.Addr, error) {
	if !strings.Contains(s, "/") {
		if a, ok := addr4(s); ok {
			return a, nil
		}
	}
	if a, ok := addr6(s); ok {
		return a, nil
	}
	return netip.Addr{}, fmt.Errorf("%s does not appear to be an IPv4 or IPv6 address", quote(s))
}

// ParseNetwork reads a network as Python's ipaddress.ip_network does with
// strict=False: an address alone is a network of one, the bits of the
// address beyond the prefix are dropped, and an IPv4 network's mask may be a
// netmask or a hostmask.
func ParseNetwork(s string) (netip.Prefix, error) {
	parts := strings.Split(s, "/")
	if len(parts) <= 2 {
		if a, ok := addr4(parts[0]); ok {
			bits, ok := 32, true
			if len(parts) == 2 {
				bits, ok = mask4(parts[1])
			}
			if ok {
				return netip.PrefixFrom(a, bits).Masked(), nil
			}
		}
		if a, ok := addr6(parts[0]); ok {
			bits, ok := 128, true
			if len(parts) == 2 {
				bits, ok = prefixLength(parts[1], 128)
			}
			if ok {
				return netip.PrefixFrom(a, bits).Masked(), nil
			}
		}
	}
	return netip.Prefix{}, fmt.Errorf("%s does not appear to be an IPv4 or IPv6 network", quote(s))
}

// prefixLength reads a prefix length of ASCII digits, leading zeros allowed.
func prefixLength(s string, most int) (int, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	s = strings.TrimLeft(s, "0")
	if len(s) > 3 {
		return 0, false
	}
	n, _ := strconv.Atoi("0" + s)
	return n, n <= most
}

// mask4 reads an IPv4 mask: a prefix length, a netmask or a hostmask.
func mask4(s string) (int, bool) {
	if n, ok := prefixLength(s, 32); ok {
		return n, true
	}
	a, ok := addr4(s)
	if !ok {
		return 0, false
	}
	b := a.As4()
	m := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	if n, ok := netmask(m); ok {
		return n, true
	}
	return netmask(^m)
}

// netmask is the prefix length of a mask of ones followed by zeros.
func netmask(m uint32) (int, bool) {
	ones := 0
	for ones < 32 && m&(1<<(31-ones)) != 0 {
		ones++
	}
	return ones, ones == 32 || m<<ones == 0
}

// formatAddr writes an address as Python's ipaddress does, which is as
// netip does: an IPv4-mapped IPv6 address ends in dotted decimal.
func formatAddr(a netip.Addr) string { return a.String() }

// formatPrefix writes a network as Python's ipaddress does.
func formatPrefix(p netip.Prefix) string {
	return formatAddr(p.Addr()) + "/" + strconv.Itoa(p.Bits())
}

// comparePrefix orders networks by their addresses, then their lengths.
func comparePrefix(a, b netip.Prefix) int {
	if c := a.Addr().Compare(b.Addr()); c != 0 {
		return c
	}
	return a.Bits() - b.Bits()
}
