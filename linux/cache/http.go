package cache

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The door reads a request as Python's http.server did: what it accepts,
// what it refuses, and what it answers to what it refuses.

const (
	longestLine = 65536 // bytes in the request line or a header line
	mostHeaders = 100
)

// phrases are the reason phrase and the explanation of each status.
var phrases = map[int][2]string{
	100: {"Continue", "Request received, please continue"},
	400: {"Bad Request", "Bad request syntax or unsupported method"},
	401: {"Unauthorized", "No permission -- see authorization schemes"},
	402: {"Payment Required", "No payment -- see charging schemes"},
	403: {"Forbidden", "Request forbidden -- authorization will not help"},
	404: {"Not Found", "Nothing matches the given URI"},
	405: {"Method Not Allowed", "Specified method is invalid for this resource"},
	406: {"Not Acceptable", "URI not available in preferred format"},
	407: {"Proxy Authentication Required", "You must authenticate with this proxy before proceeding"},
	408: {"Request Timeout", "Request timed out; try again later"},
	409: {"Conflict", "Request conflict"},
	410: {"Gone", "URI no longer exists and has been permanently removed"},
	411: {"Length Required", "Client must specify Content-Length"},
	412: {"Precondition Failed", "Precondition in headers is false"},
	413: {"Request Entity Too Large", "Entity is too large"},
	414: {"Request-URI Too Long", "URI is too long"},
	415: {"Unsupported Media Type", "Entity body in unsupported format"},
	416: {"Requested Range Not Satisfiable", "Cannot satisfy request range"},
	417: {"Expectation Failed", "Expect condition could not be satisfied"},
	418: {"I'm a Teapot", "Server refuses to brew coffee because it is a teapot."},
	421: {"Misdirected Request", "Server is not able to produce a response"},
	422: {"Unprocessable Entity", ""},
	423: {"Locked", ""},
	424: {"Failed Dependency", ""},
	425: {"Too Early", ""},
	426: {"Upgrade Required", ""},
	428: {"Precondition Required", "The origin server requires the request to be conditional"},
	429: {"Too Many Requests", "The user has sent too many requests in a given amount of time (\"rate limiting\")"},
	431: {"Request Header Fields Too Large", "The server is unwilling to process the request because its header fields are too large"},
	451: {"Unavailable For Legal Reasons", "The server is denying access to the resource as a consequence of a legal demand"},
	500: {"Internal Server Error", "Server got itself in trouble"},
	501: {"Not Implemented", "Server does not support this operation"},
	502: {"Bad Gateway", "Invalid responses from another server/proxy"},
	503: {"Service Unavailable", "The server cannot process the request due to a high load"},
	504: {"Gateway Timeout", "The gateway server did not receive a timely response"},
	505: {"HTTP Version Not Supported", "Cannot fulfill request"},
	506: {"Variant Also Negotiates", ""},
	507: {"Insufficient Storage", ""},
	508: {"Loop Detected", ""},
	510: {"Not Extended", ""},
	511: {"Network Authentication Required", "The client needs to authenticate to gain network access"},
}

// statusNames are the names of the statuses that sendError answers with, as
// the explanation on its page has them.
var statusNames = map[int]string{
	400: "BAD_REQUEST",
	414: "REQUEST_URI_TOO_LONG",
	431: "REQUEST_HEADER_FIELDS_TOO_LARGE",
	501: "NOT_IMPLEMENTED",
	505: "HTTP_VERSION_NOT_SUPPORTED",
}

const errorPage = `<!DOCTYPE HTML PUBLIC "-//W3C//DTD HTML 4.01//EN"
        "http://www.w3.org/TR/html4/strict.dtd">
<html>
    <head>
        <meta http-equiv="Content-Type" content="text/html;charset=utf-8">
        <title>Error response</title>
    </head>
    <body>
        <h1>Error response</h1>
        <p>Error code: %d</p>
        <p>Message: %s.</p>
        <p>Error code explanation: HTTPStatus.%s - %s.</p>
    </body>
</html>
`

// request is a client's request. Its text is ISO 8859-1, each byte a
// character.
type request struct {
	command string
	path    string
	version string // "HTTP/0.9" until the request line says otherwise
	fields  []field
}

type field struct{ name, value string }

// get is the value of the first header of a name, in any case.
func (r *request) get(name string) (string, bool) {
	for _, f := range r.fields {
		if strings.EqualFold(f.name, name) && isASCII(f.name) {
			return f.value, true
		}
	}
	return "", false
}

func (r *request) getOr(name, otherwise string) string {
	if v, ok := r.get(name); ok {
		return v
	}
	return otherwise
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// latin1 is bytes as ISO 8859-1 text.
func latin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

// latin1Bytes is ISO 8859-1 text as bytes.
func latin1Bytes(s string) []byte {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		b = append(b, byte(r)) //nolint:gosec // Latin-1 text: every rune is below 256
	}
	return b
}

// answer is the beginning of what the door answers: nothing at all to a
// request of HTTP/0.9.
type answer struct {
	version string
	buf     []byte
}

func (a *answer) statusOnly(code int, message string) {
	if a.version != "HTTP/0.9" {
		a.buf = append(a.buf, latin1Bytes(fmt.Sprintf("HTTP/1.1 %d %s\r\n", code, message))...)
	}
}

func (a *answer) status(code int, message string) {
	a.statusOnly(code, message)
	a.header("Date", time.Now().UTC().Format(http.TimeFormat))
}

func (a *answer) header(name, value string) {
	if a.version != "HTTP/0.9" {
		a.buf = append(a.buf, latin1Bytes(name+": "+value+"\r\n")...)
	}
}

func (a *answer) end(w io.Writer) error {
	if a.version == "HTTP/0.9" {
		return nil
	}
	a.buf = append(a.buf, "\r\n"...)
	_, err := w.Write(a.buf)
	a.buf = nil
	return err
}

func phrase(code int) string {
	if p, ok := phrases[code]; ok {
		return p[0]
	}
	return ""
}

// sendError answers with an error and a page that explains it.
func sendError(w io.Writer, version, command string, code int, message, explain string) {
	p, ok := phrases[code]
	if !ok {
		p = [2]string{"???", "???"}
	}
	if message == "" {
		message = p[0]
	}
	if explain == "" {
		explain = p[1]
	}
	a := answer{version: version}
	a.status(code, message)
	a.header("Connection", "close")
	var body []byte
	if code >= 200 && code != 204 && code != 205 && code != 304 {
		body = []byte(fmt.Sprintf(errorPage, code, escapeHTML(message), statusNames[code], escapeHTML(explain)))
		a.header("Content-Type", "text/html;charset=utf-8")
		a.header("Content-Length", strconv.Itoa(len(body)))
	}
	if a.end(w) != nil {
		return
	}
	if command != "HEAD" && len(body) > 0 {
		_, _ = w.Write(body)
	}
}

func escapeHTML(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// readLine reads up to limit bytes, through the end of a line. At the end of
// the stream it is what there is.
func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for len(line) < limit {
		c, err := r.ReadByte()
		if errors.Is(err, io.EOF) {
			return line, nil
		}
		if err != nil {
			return line, err
		}
		line = append(line, c)
		if c == '\n' {
			break
		}
	}
	return line, nil
}

// readRequest reads a request. It answers itself what it refuses, and false
// says that there is nothing more to do.
func readRequest(r *bufio.Reader, w io.Writer) (*request, bool) {
	raw, err := readLine(r, longestLine+1)
	if err != nil {
		return nil, false
	}
	if len(raw) > longestLine {
		sendError(w, "", "", 414, "", "")
		return nil, false
	}
	if len(raw) == 0 {
		return nil, false
	}
	line := strings.TrimRight(latin1(raw), "\r\n")
	words := strings.FieldsFunc(line, isSpace)
	if len(words) == 0 {
		return nil, false
	}
	req := &request{version: "HTTP/0.9"}
	if len(words) >= 3 {
		version := words[len(words)-1]
		major, minor, ok := httpVersion(version)
		if !ok {
			sendError(w, req.version, "", 400, "Bad request version ("+repr(version)+")", "")
			return nil, false
		}
		if major.Cmp(big.NewInt(2)) > 0 || major.Cmp(big.NewInt(2)) == 0 && minor.Sign() >= 0 {
			sendError(w, req.version, "", 505, "Invalid HTTP version ("+version[len("HTTP/"):]+")", "")
			return nil, false
		}
		req.version = version
	}
	if len(words) < 2 || len(words) > 3 {
		sendError(w, req.version, "", 400, "Bad request syntax ("+repr(line)+")", "")
		return nil, false
	}
	if len(words) == 2 && words[0] != "GET" {
		sendError(w, req.version, "", 400, "Bad HTTP/0.9 request type ("+repr(words[0])+")", "")
		return nil, false
	}
	req.command, req.path = words[0], words[1]
	if strings.HasPrefix(req.path, "//") {
		req.path = "/" + strings.TrimLeft(req.path, "/")
	}
	var block []byte
	for n := 0; ; {
		raw, err := readLine(r, longestLine+1)
		if err != nil {
			return nil, false
		}
		if len(raw) > longestLine {
			sendError(w, req.version, req.command, 431, "Line too long", fmt.Sprintf("got more than %d bytes when reading header line", longestLine))
			return nil, false
		}
		block = append(block, raw...)
		if n++; n > mostHeaders {
			sendError(w, req.version, req.command, 431, "Too many headers", fmt.Sprintf("got more than %d headers", mostHeaders))
			return nil, false
		}
		if s := string(raw); s == "\r\n" || s == "\n" || s == "" {
			break
		}
	}
	req.fields = parseFields(latin1(block))
	if strings.ToLower(req.getOr("Expect", "")) == "100-continue" && req.version >= "HTTP/1.1" {
		a := answer{version: req.version}
		a.statusOnly(100, phrase(100))
		if a.end(w) != nil {
			return nil, false
		}
	}
	return req, true
}

// httpVersion reads the numbers of HTTP/MAJOR.MINOR, which may be signed
// and have underscores between digits.
func httpVersion(v string) (major, minor *big.Int, ok bool) {
	base, found := strings.CutPrefix(v, "HTTP/")
	if !found {
		return nil, nil, false
	}
	n := strings.Split(base, ".")
	if len(n) != 2 {
		return nil, nil, false
	}
	major, ok1 := integer(n[0])
	minor, ok2 := integer(n[1])
	return major, minor, ok1 && ok2
}

// integer reads a decimal integer with an optional sign, white space around
// it and single underscores between digits, which may be any decimal digits.
func integer(s string) (*big.Int, bool) {
	s = strings.TrimFunc(s, isSpace)
	negative := strings.HasPrefix(s, "-")
	if negative || strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	var digits []byte
	underscore := true // none may come first
	for _, r := range s {
		if r == '_' {
			if underscore {
				return nil, false
			}
			underscore = true
			continue
		}
		d, ok := digit(r)
		if !ok {
			return nil, false
		}
		digits = append(digits, '0'+d)
		underscore = false
	}
	if underscore {
		return nil, false
	}
	n, ok := new(big.Int).SetString(string(digits), 10)
	if negative {
		n.Neg(n)
	}
	return n, ok
}

// digit is the value of a decimal digit of any script. Each script's digits
// are ten characters in a row, from 0 to 9.
func digit(r rune) (byte, bool) {
	if '0' <= r && r <= '9' {
		return byte(r - '0'), true
	}
	if !unicode.Is(unicode.Nd, r) {
		return 0, false
	}
	n := 0
	for unicode.Is(unicode.Nd, r-rune(n)-1) {
		n++
	}
	return byte(n % 10), true
}

// header is a line that a header block may have: a header, the continuation
// of one, or a Unix "From " line.
var header = regexp.MustCompile(`^(?:From |[\x21-\x39\x3b-\x7e]*:|[\t ])`)

// parseFields reads the headers in a block of lines, which ends at the first
// line that is not one, as the email package reads them.
func parseFields(block string) []field {
	var lines []string
	for block != "" {
		end := strings.IndexAny(block, "\r\n")
		switch {
		case end < 0:
			end = len(block)
		case strings.HasPrefix(block[end:], "\r\n"):
			end += 2
		default:
			end++
		}
		if !header.MatchString(block[:end]) {
			break
		}
		lines = append(lines, block[:end])
		block = block[end:]
	}
	var fields []field
	var last []string
	flush := func() {
		if len(last) > 0 {
			name, value, _ := strings.Cut(last[0], ":")
			value = strings.TrimLeft(value, " \t") + strings.Join(last[1:], "")
			fields = append(fields, field{name, strings.TrimRight(value, "\r\n")})
		}
		last = nil
	}
	for i, line := range lines {
		if line[0] == ' ' || line[0] == '\t' {
			if len(last) > 0 {
				last = append(last, line)
			}
			continue
		}
		flush()
		if strings.HasPrefix(line, "From ") {
			if i > 0 && i == len(lines)-1 {
				return fields
			}
			continue
		}
		if strings.IndexByte(line, ':') == 0 {
			continue
		}
		last = []string{line}
	}
	flush()
	return fields
}

// isSpace is whether a character is white space.
func isSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', 0x1c, 0x1d, 0x1e, 0x1f, ' ', 0x85, 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return 0x2000 <= r && r <= 0x200a
}

// repr is a string as Python writes it in a program, for ISO 8859-1 text.
func repr(s string) string {
	quote := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = `"`
	}
	var b strings.Builder
	b.WriteString(quote)
	for _, r := range s {
		switch {
		case string(r) == quote || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || 0x7f <= r && r <= 0xa0 || r == 0xad:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString(quote)
	return b.String()
}
