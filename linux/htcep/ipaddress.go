package htcep

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Addresses and networks are read as Python's ipaddress reads them, which
// accepts what the settings and reports of earlier releases hold.

// Repr is a string as Python's repr writes it, which is how the messages
// that earlier releases wrote quote what they could not read.
func Repr(s string) string {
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
	return netip.Addr{}, fmt.Errorf("%s does not appear to be an IPv4 or IPv6 address", Repr(s))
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
	return netip.Prefix{}, fmt.Errorf("%s does not appear to be an IPv4 or IPv6 network", Repr(s))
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
