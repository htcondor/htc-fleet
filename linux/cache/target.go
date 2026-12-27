package cache

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// objectPath is the object that a request is for, as Pelican gets it.
func objectPath(target string) (string, error) {
	path, query, err := splitTarget(target)
	if err != nil {
		return "", err
	}
	if hasKey(query, "authz") {
		return "", &refused{403, "only public objects are kept here"}
	}
	path, ok := unquote(path, true)
	if !ok {
		return "", &refused{400, "not the path of an object"}
	}
	if !strings.HasPrefix(path, "/") || strings.ContainsFunc(path, func(r rune) bool { return r < 32 || r == 127 }) {
		return "", &refused{400, "not the path of an object"}
	}
	path = "/" + strings.TrimLeft(normpath(path), "/")
	if api.MatchString(path) {
		return "", &refused{403, "this is not for jobs"}
	}
	return quote(path), nil
}

// api are the paths of Pelican's own interface, in any case.
var api = regexp.MustCompile(`^/(?:` + anyCase("pelican/") + `)?` + anyCase("api") + `(?:/|$)`)

// anyCase is a regular expression that matches text in any case. The dotted
// and dotless i are an i as well.
func anyCase(text string) string {
	var b strings.Builder
	for _, r := range text {
		same := []rune{r}
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			same = append(same, f)
		}
		if strings.ContainsRune("iIİı", r) {
			same = []rune("iIİı")
		}
		if len(same) == 1 {
			b.WriteString(regexp.QuoteMeta(string(r)))
			continue
		}
		b.WriteByte('[')
		for _, s := range same {
			b.WriteString(regexp.QuoteMeta(string(s)))
		}
		b.WriteByte(']')
	}
	return b.String()
}

const schemeChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+-."

// splitTarget is the path and the query of a request's target, which may be
// a whole URL. errDropped says that the target cannot be split.
func splitTarget(url string) (path, query string, err error) {
	url = strings.TrimLeft(url, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\t\n\x0b\x0c\r\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ")
	url = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(url)
	if i := strings.IndexByte(url, ':'); i > 0 && strings.Trim(url[:i], schemeChars) == "" {
		url = url[i+1:]
	}
	if strings.HasPrefix(url, "//") {
		end := len(url)
		if i := strings.IndexAny(url[2:], "/?#"); i >= 0 {
			end = i + 2
		}
		netloc := url[2:end]
		url = url[end:]
		open, closed := strings.Contains(netloc, "["), strings.Contains(netloc, "]")
		if open != closed {
			return "", "", errDropped
		}
		if open && !bracketedNetloc(netloc) {
			return "", "", errDropped
		}
	}
	url, _, _ = strings.Cut(url, "#")
	path, query, _ = strings.Cut(url, "?")
	return path, query, nil
}

func bracketedNetloc(netloc string) bool {
	hostPort := netloc[strings.LastIndex(netloc, "@")+1:]
	var host string
	if before, bracketed, found := strings.Cut(hostPort, "["); found {
		if before != "" {
			return false
		}
		var port string
		host, port, _ = strings.Cut(bracketed, "]")
		if port != "" && !strings.HasPrefix(port, ":") {
			return false
		}
	} else {
		host, _, _ = strings.Cut(hostPort, ":")
	}
	if strings.HasPrefix(host, "v") {
		return future.MatchString(host)
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.Is6()
}

var future = regexp.MustCompile(`^v[a-fA-F0-9]+\..+$`)

// hasKey is whether a query has a key, with or without a value.
func hasKey(query, key string) bool {
	for _, part := range strings.Split(query, "&") {
		if part == "" {
			continue
		}
		name, _, _ := strings.Cut(part, "=")
		if name, _ = unquote(strings.ReplaceAll(name, "+", " "), false); name == key {
			return true
		}
	}
	return false
}

// unquote replaces the %XX escapes in the runs of ASCII characters of a
// text by the characters whose UTF-8 they are. Strictly, false says that
// they are not UTF-8; otherwise what is not is replaced by U+FFFD.
func unquote(s string, strict bool) (string, bool) {
	if !strings.Contains(s, "%") {
		return s, true
	}
	var b strings.Builder
	for s != "" {
		end := strings.IndexFunc(s, func(r rune) bool { return r >= 0x80 })
		if end != 0 {
			if end < 0 {
				end = len(s)
			}
			raw := unescape(s[:end])
			if strict && !utf8.Valid(raw) {
				return "", false
			}
			b.WriteString(decode(raw))
			s = s[end:]
			continue
		}
		end = strings.IndexFunc(s, func(r rune) bool { return r < 0x80 })
		if end < 0 {
			end = len(s)
		}
		b.WriteString(s[:end])
		s = s[end:]
	}
	return b.String(), true
}

func unescape(s string) []byte {
	bits := strings.Split(s, "%")
	out := []byte(bits[0])
	for _, item := range bits[1:] {
		if len(item) >= 2 && isHex(item[0]) && isHex(item[1]) {
			out = append(out, unhex(item[0])<<4|unhex(item[1]))
			out = append(out, item[2:]...)
		} else {
			out = append(out, '%')
			out = append(out, item...)
		}
	}
	return out
}

func isHex(c byte) bool { return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F' }

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

// normpath is a path without "." and "..", and with one slash between names.
func normpath(path string) string {
	if path == "" {
		return "."
	}
	initial := ""
	if strings.HasPrefix(path, "/") {
		initial = "/"
		if strings.HasPrefix(path, "//") && !strings.HasPrefix(path, "///") {
			initial = "//"
		}
	}
	var names []string
	for _, n := range strings.Split(path, "/") {
		switch {
		case n == "" || n == ".":
		case n != ".." || initial == "" && len(names) == 0 || len(names) > 0 && names[len(names)-1] == "..":
			names = append(names, n)
		case len(names) > 0:
			names = names[:len(names)-1]
		}
	}
	if p := initial + strings.Join(names, "/"); p != "" {
		return p
	}
	return "."
}

// quote is a path with each byte of its UTF-8 but letters, digits, "_.-~"
// and "/" escaped as %XX.
func quote(path string) string {
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		c := path[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("_.-~/", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// decode is UTF-8 as text, with U+FFFD for each longest part of a sequence
// that cannot be completed.
func decode(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var s strings.Builder
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r != utf8.RuneError || n > 1 {
			s.WriteRune(r)
			b = b[n:]
			continue
		}
		s.WriteRune(utf8.RuneError)
		b = b[incomplete(b):]
	}
	return s.String()
}

// incomplete is the length of the longest start of a UTF-8 sequence at the
// beginning of b, which is not a whole one; at least 1.
func incomplete(b []byte) int {
	lo, hi := byte(0x80), byte(0xbf)
	var need int
	switch c := b[0]; {
	case 0xc2 <= c && c <= 0xdf:
		need = 1
	case c == 0xe0:
		need, lo = 2, 0xa0
	case c == 0xed:
		need, hi = 2, 0x9f
	case 0xe1 <= c && c <= 0xef:
		need = 2
	case c == 0xf0:
		need, lo = 3, 0x90
	case c == 0xf4:
		need, hi = 3, 0x8f
	case 0xf1 <= c && c <= 0xf3:
		need = 3
	default:
		return 1
	}
	n := 1
	for ; n <= need && n < len(b); n++ {
		c := b[n]
		if n == 1 && (c < lo || c > hi) || n > 1 && (c < 0x80 || c > 0xbf) {
			break
		}
	}
	return n
}

// jsonString is a string in JSON, with only ASCII in it.
func jsonString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && n == 1 {
			fmt.Fprintf(&b, `\u%04x`, 0xdc00+int(s[0]))
			s = s[1:]
			continue
		}
		s = s[n:]
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || 0x7f <= r && r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		case r >= 0x10000:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
