package htcep

import (
	"strings"
	"unicode/utf8"
)

// Decode reads UTF-8, each ill-formed sequence as one U+FFFD: as much of a
// sequence as could begin a character counts as one, as Unicode recommends.
func Decode(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var s strings.Builder
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n == 1 {
			n = 1 + continued(b)
		}
		s.WriteRune(r)
		b = b[n:]
	}
	return s.String()
}

// continued is how many bytes after an ill-formed sequence's first could
// continue the character that it begins.
func continued(b []byte) int {
	lo, hi, need := byte(0x80), byte(0xbf), 0
	switch c := b[0]; {
	case c >= 0xc2 && c <= 0xdf:
		need = 1
	case c == 0xe0:
		lo, need = 0xa0, 2
	case c == 0xed:
		hi, need = 0x9f, 2
	case c >= 0xe1 && c <= 0xef:
		need = 2
	case c == 0xf0:
		lo, need = 0x90, 3
	case c == 0xf4:
		hi, need = 0x8f, 3
	case c >= 0xf1 && c <= 0xf3:
		need = 3
	}
	n := 0
	for n < need && 1+n < len(b) && b[1+n] >= lo && b[1+n] <= hi {
		lo, hi = 0x80, 0xbf
		n++
	}
	return n
}
