package report

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// jkind is what a JSON value is. Whole numbers and decimals are told apart,
// as are the keys' order in an object.
type jkind int

const (
	jnull jkind = iota
	jbool
	jint
	jfloat
	jstring
	jarray
	jobject
)

// jvalue is a JSON value.
type jvalue struct {
	kind jkind
	b    bool
	i    *big.Int
	f    float64
	s    string
	arr  []jvalue
	keys []string // in the order first seen
	vals map[string]jvalue
}

func jInt(n int64) jvalue       { return jvalue{kind: jint, i: big.NewInt(n)} }
func jString(s string) jvalue   { return jvalue{kind: jstring, s: s} }
func jObject() jvalue           { return jvalue{kind: jobject, vals: map[string]jvalue{}} }
func (v jvalue) isObject() bool { return v.kind == jobject }

// get is the value of a key of an object, and whether it has the key.
func (v jvalue) get(key string) (jvalue, bool) {
	if v.kind != jobject {
		return jvalue{}, false
	}
	x, ok := v.vals[key]
	return x, ok
}

// set gives a key of an object a value, where the key is if it has it, or
// last.
func (v *jvalue) set(key string, x jvalue) {
	if _, ok := v.vals[key]; !ok {
		v.keys = append(v.keys, key)
	}
	v.vals[key] = x
}

// parseJSON reads a JSON document, with NaN, Infinity and -Infinity as
// numbers, or as null if constNull.
func parseJSON(text string, constNull bool) (jvalue, error) {
	p := &jparser{s: text, constNull: constNull}
	p.space()
	v, err := p.value(0)
	if err != nil {
		return jvalue{}, err
	}
	p.space()
	if p.i != len(p.s) {
		return jvalue{}, fmt.Errorf("extra data at %d", p.i)
	}
	return v, nil
}

type jparser struct {
	s         string
	i         int
	constNull bool
}

var errJSON = errors.New("not JSON")

func (p *jparser) space() {
	for p.i < len(p.s) && strings.IndexByte(" \t\n\r", p.s[p.i]) >= 0 {
		p.i++
	}
}

func (p *jparser) value(depth int) (jvalue, error) {
	if depth > 1000 || p.i >= len(p.s) {
		return jvalue{}, errJSON
	}
	rest := p.s[p.i:]
	switch c := rest[0]; {
	case c == '{':
		return p.object(depth)
	case c == '[':
		return p.array(depth)
	case c == '"':
		s, err := p.str()
		return jString(s), err
	case strings.HasPrefix(rest, "null"):
		p.i += 4
		return jvalue{}, nil
	case strings.HasPrefix(rest, "true"):
		p.i += 4
		return jvalue{kind: jbool, b: true}, nil
	case strings.HasPrefix(rest, "false"):
		p.i += 5
		return jvalue{kind: jbool}, nil
	case strings.HasPrefix(rest, "NaN"):
		p.i += 3
		return p.constant(math.NaN()), nil
	case strings.HasPrefix(rest, "Infinity"):
		p.i += 8
		return p.constant(math.Inf(1)), nil
	case strings.HasPrefix(rest, "-Infinity"):
		p.i += 9
		return p.constant(math.Inf(-1)), nil
	}
	return p.num()
}

func (p *jparser) constant(f float64) jvalue {
	if p.constNull {
		return jvalue{}
	}
	return jvalue{kind: jfloat, f: f}
}

func (p *jparser) num() (jvalue, error) {
	start := p.i
	digits := func() int {
		n := 0
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
			n++
		}
		return n
	}
	if p.i < len(p.s) && p.s[p.i] == '-' {
		p.i++
	}
	switch {
	case p.i < len(p.s) && p.s[p.i] == '0':
		p.i++
	case digits() == 0:
		return jvalue{}, errJSON
	}
	whole := true
	if p.i+1 < len(p.s) && p.s[p.i] == '.' && p.s[p.i+1] >= '0' && p.s[p.i+1] <= '9' {
		p.i++
		digits()
		whole = false
	}
	if p.i < len(p.s) && (p.s[p.i] == 'e' || p.s[p.i] == 'E') {
		at := p.i
		p.i++
		if p.i < len(p.s) && (p.s[p.i] == '+' || p.s[p.i] == '-') {
			p.i++
		}
		if digits() == 0 {
			p.i = at
		} else {
			whole = false
		}
	}
	text := p.s[start:p.i]
	if whole {
		n, _ := new(big.Int).SetString(text, 10)
		return jvalue{kind: jint, i: n}, nil
	}
	f, ok := htcep.ParseFloat(text)
	if !ok {
		return jvalue{}, errJSON
	}
	return jvalue{kind: jfloat, f: f}, nil
}

func (p *jparser) str() (string, error) {
	p.i++ // the opening quote
	var b strings.Builder
	for {
		if p.i >= len(p.s) {
			return "", errJSON
		}
		c := p.s[p.i]
		switch {
		case c == '"':
			p.i++
			return b.String(), nil
		case c < 0x20:
			return "", errJSON
		case c == '\\':
			if p.i+1 >= len(p.s) {
				return "", errJSON
			}
			e := p.s[p.i+1]
			p.i += 2
			switch e {
			case '"', '\\', '/':
				b.WriteByte(e)
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'u':
				r, ok := p.hex4()
				if !ok {
					return "", errJSON
				}
				if utf16.IsSurrogate(r) && strings.HasPrefix(p.s[p.i:], `\u`) {
					at := p.i
					p.i += 2
					if r2, ok := p.hex4(); ok && utf16.DecodeRune(r, r2) != utf8.RuneError {
						r = utf16.DecodeRune(r, r2)
					} else {
						p.i = at
					}
				}
				b.WriteRune(r)
			default:
				return "", errJSON
			}
		default:
			r, n := utf8.DecodeRuneInString(p.s[p.i:])
			b.WriteRune(r)
			p.i += n
		}
	}
}

func (p *jparser) hex4() (rune, bool) {
	if p.i+4 > len(p.s) {
		return 0, false
	}
	var r rune
	for _, c := range []byte(p.s[p.i : p.i+4]) {
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	p.i += 4
	return r, true
}

func (p *jparser) array(depth int) (jvalue, error) {
	p.i++
	out := jvalue{kind: jarray, arr: []jvalue{}}
	p.space()
	if p.i < len(p.s) && p.s[p.i] == ']' {
		p.i++
		return out, nil
	}
	for {
		p.space()
		v, err := p.value(depth + 1)
		if err != nil {
			return jvalue{}, err
		}
		out.arr = append(out.arr, v)
		p.space()
		if p.i >= len(p.s) {
			return jvalue{}, errJSON
		}
		switch p.s[p.i] {
		case ',':
			p.i++
		case ']':
			p.i++
			return out, nil
		default:
			return jvalue{}, errJSON
		}
	}
}

func (p *jparser) object(depth int) (jvalue, error) {
	p.i++
	out := jObject()
	p.space()
	if p.i < len(p.s) && p.s[p.i] == '}' {
		p.i++
		return out, nil
	}
	for {
		p.space()
		if p.i >= len(p.s) || p.s[p.i] != '"' {
			return jvalue{}, errJSON
		}
		key, err := p.str()
		if err != nil {
			return jvalue{}, err
		}
		p.space()
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return jvalue{}, errJSON
		}
		p.i++
		p.space()
		v, err := p.value(depth + 1)
		if err != nil {
			return jvalue{}, err
		}
		out.set(key, v)
		p.space()
		if p.i >= len(p.s) {
			return jvalue{}, errJSON
		}
		switch p.s[p.i] {
		case ',':
			p.i++
		case '}':
			p.i++
			return out, nil
		default:
			return jvalue{}, errJSON
		}
	}
}

// encode writes a value as JSON in ASCII, with items separated by item and
// keys from values by key.
func (v jvalue) encode(b *strings.Builder, item, key string) {
	switch v.kind {
	case jnull:
		b.WriteString("null")
	case jbool:
		if v.b {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case jint:
		b.WriteString(v.i.String())
	case jfloat:
		switch {
		case math.IsNaN(v.f):
			b.WriteString("NaN")
		case math.IsInf(v.f, 1):
			b.WriteString("Infinity")
		case math.IsInf(v.f, -1):
			b.WriteString("-Infinity")
		default:
			b.WriteString(htcep.FormatFloat(v.f))
		}
	case jstring:
		quote(b, v.s)
	case jarray:
		b.WriteByte('[')
		for i, x := range v.arr {
			if i > 0 {
				b.WriteString(item)
			}
			x.encode(b, item, key)
		}
		b.WriteByte(']')
	case jobject:
		b.WriteByte('{')
		for i, k := range v.keys {
			if i > 0 {
				b.WriteString(item)
			}
			quote(b, k)
			b.WriteString(key)
			v.vals[k].encode(b, item, key)
		}
		b.WriteByte('}')
	}
}

// text is a value as JSON, with the separators that json.dump uses by
// default, or compact.
func (v jvalue) text(compact bool) string {
	var b strings.Builder
	if compact {
		v.encode(&b, ",", ":")
	} else {
		v.encode(&b, ", ", ": ")
	}
	return b.String()
}

// quote writes a JSON string in ASCII: what is not printable ASCII is
// escaped.
func quote(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r >= ' ' && r <= '~':
				b.WriteRune(r)
			case r > 0xffff:
				r1, r2 := utf16.EncodeRune(r)
				fmt.Fprintf(b, `\u%04x\u%04x`, r1, r2)
			default:
				fmt.Fprintf(b, `\u%04x`, r)
			}
		}
	}
	b.WriteByte('"')
}
