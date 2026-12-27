package releases

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The values of a release as JSON holds them. An object keeps its keys in the
// order in which they were read or added, so that what is written follows the
// source.
//
// A value is *Object, []any, string, Int, float64, bool or nil.

// Object is a JSON object whose keys keep their order.
type Object struct {
	keys []string
	m    map[string]any
}

// NewObject returns an object with the pairs given as key, value, key, value...
func NewObject(pairs ...any) *Object {
	o := &Object{m: map[string]any{}}
	for i := 0; i+1 < len(pairs); i += 2 {
		o.Set(pairs[i].(string), pairs[i+1]) //nolint:forcetypeassert // the caller's own keys
	}
	return o
}

// Int is a JSON integer, as its decimal text.
type Int string

// IntOf is n as an Int.
func IntOf(n int64) Int { return Int(strconv.FormatInt(n, 10)) }

// Keys are the object's keys, in order.
func (o *Object) Keys() []string { return o.keys }

// Len is how many keys the object has.
func (o *Object) Len() int { return len(o.keys) }

// Get returns the value of key.
func (o *Object) Get(key string) (any, bool) {
	v, ok := o.m[key]
	return v, ok
}

// Has reports whether the object has key.
func (o *Object) Has(key string) bool {
	_, ok := o.m[key]
	return ok
}

// Set gives key a value. A new key goes last; one the object has keeps its place.
func (o *Object) Set(key string, v any) {
	if _, ok := o.m[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.m[key] = v
}

// Delete removes key.
func (o *Object) Delete(key string) {
	if _, ok := o.m[key]; !ok {
		return
	}
	delete(o.m, key)
	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			break
		}
	}
}

// Clone copies the object, and every object and list within it.
func (o *Object) Clone() *Object {
	c, _ := clone(o).(*Object) //nolint:errcheck // an *Object's clone is one
	return c
}

func clone(v any) any {
	switch v := v.(type) {
	case *Object:
		c := &Object{keys: append([]string(nil), v.keys...), m: make(map[string]any, len(v.m))}
		for k, x := range v.m {
			c.m[k] = clone(x)
		}
		return c
	case []any:
		c := make([]any, len(v))
		for i, x := range v {
			c[i] = clone(x)
		}
		return c
	}
	return v
}

// str is the value of key if it is a string, or "".
func (o *Object) str(key string) string {
	s, _ := o.m[key].(string) //nolint:errcheck // not a string is ""
	return s
}

// obj is the value of key if it is an object, or nil.
func (o *Object) obj(key string) *Object {
	x, _ := o.m[key].(*Object) //nolint:errcheck // not an object is nil
	return x
}

// list is the value of key if it is a list, or nil.
func (o *Object) list(key string) []any {
	x, _ := o.m[key].([]any) //nolint:errcheck // not a list is nil
	return x
}

// Parse reads one JSON value. Integers keep their digits; numbers with a
// fraction or an exponent are float64.
func Parse(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := parseValue(dec)
	if err != nil {
		return nil, err
	}
	if rest := bytes.TrimLeft(data[dec.InputOffset():], " \t\r\n"); len(rest) > 0 {
		return nil, fmt.Errorf("extra data at offset %d", dec.InputOffset())
	}
	return v, nil
}

func parseValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := NewObject()
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, ok := kt.(string)
				if !ok {
					return nil, fmt.Errorf("object key %v is not a string", kt)
				}
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				o.Set(k, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return o, nil
		case '[':
			list := []any{}
			for dec.More() {
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return list, nil
		}
		return nil, fmt.Errorf("unexpected %v", t)
	case json.Number:
		s := string(t)
		if strings.ContainsAny(s, ".eE") {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil && !errors.Is(err, strconv.ErrRange) {
				return nil, err
			}
			return f, nil
		}
		if s == "-0" {
			s = "0"
		}
		return Int(s), nil
	}
	return tok, nil // string, bool or nil
}

// Indented is v as JSON with each item on a line of its own, indented by two
// spaces a level, and non-ASCII characters escaped.
func Indented(v any) []byte {
	var b bytes.Buffer
	encode(&b, v, "  ", 0)
	return b.Bytes()
}

// Compact is v as JSON with no space between its items, and non-ASCII
// characters escaped.
func Compact(v any) []byte {
	var b bytes.Buffer
	encode(&b, v, "", 0)
	return b.Bytes()
}

func encode(b *bytes.Buffer, v any, indent string, level int) {
	newline := func(level int) {
		if indent != "" {
			b.WriteByte('\n')
			b.WriteString(strings.Repeat(indent, level))
		}
	}
	switch v := v.(type) {
	case *Object:
		if v.Len() == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('{')
		for i, k := range v.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			newline(level + 1)
			quote(b, k)
			b.WriteByte(':')
			if indent != "" {
				b.WriteByte(' ')
			}
			encode(b, v.m[k], indent, level+1)
		}
		newline(level)
		b.WriteByte('}')
	case []any:
		if len(v) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, x := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			newline(level + 1)
			encode(b, x, indent, level+1)
		}
		newline(level)
		b.WriteByte(']')
	case string:
		quote(b, v)
	case Int:
		b.WriteString(string(v))
	case float64:
		switch {
		case math.IsNaN(v):
			b.WriteString("NaN")
		case math.IsInf(v, 1):
			b.WriteString("Infinity")
		case math.IsInf(v, -1):
			b.WriteString("-Infinity")
		default:
			b.WriteString(floatRepr(v))
		}
	case bool:
		if v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case nil:
		b.WriteString("null")
	default:
		panic(fmt.Sprintf("releases: no JSON for %T", v))
	}
}

// quote writes s as a JSON string with only printable ASCII in it.
func quote(b *bytes.Buffer, s string) {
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
				r -= 0x10000
				fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800|(r>>10)&0x3ff, 0xdc00|r&0x3ff)
			default:
				fmt.Fprintf(b, `\u%04x`, r)
			}
		}
	}
	b.WriteByte('"')
}

// floatRepr is f as Python writes a float: the fewest digits that read back
// as f, in positional notation from 1e-4 up to 1e16 and in scientific
// notation outside.
func floatRepr(f float64) string {
	e := strconv.FormatFloat(f, 'e', -1, 64) // such as -1.2345e+06
	mant, exp, _ := strings.Cut(e, "e")
	n, _ := strconv.Atoi(exp) //nolint:errcheck // FormatFloat's own exponent
	sign := ""
	if mant[0] == '-' {
		sign, mant = "-", mant[1:]
	}
	digits := strings.Replace(mant, ".", "", 1)
	if n < -4 || n >= 16 {
		m := digits[:1]
		if len(digits) > 1 {
			m += "." + digits[1:]
		}
		es := "+"
		if n < 0 {
			es, n = "-", -n
		}
		return fmt.Sprintf("%s%se%s%02d", sign, m, es, n)
	}
	if n < 0 {
		return sign + "0." + strings.Repeat("0", -n-1) + digits
	}
	if len(digits) <= n+1 {
		return sign + digits + strings.Repeat("0", n+1-len(digits)) + ".0"
	}
	return sign + digits[:n+1] + "." + digits[n+1:]
}

// pyStr is v as Python's str() shows it.
func pyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return pyRepr(v)
}

// pyRepr is v as Python's repr() shows it.
func pyRepr(v any) string {
	switch v := v.(type) {
	case *Object:
		parts := make([]string, 0, v.Len())
		for _, k := range v.keys {
			parts = append(parts, pyRepr(k)+": "+pyRepr(v.m[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []any:
		parts := make([]string, 0, len(v))
		for _, x := range v {
			parts = append(parts, pyRepr(x))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []string:
		parts := make([]string, 0, len(v))
		for _, x := range v {
			parts = append(parts, strRepr(x))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case string:
		return strRepr(v)
	case Int:
		return string(v)
	case float64:
		switch {
		case math.IsNaN(v):
			return "nan"
		case math.IsInf(v, 1):
			return "inf"
		case math.IsInf(v, -1):
			return "-inf"
		}
		return floatRepr(v)
	case bool:
		if v {
			return "True"
		}
		return "False"
	case nil:
		return "None"
	}
	return fmt.Sprint(v)
}

// strRepr is s as Python's repr() of a str shows it.
func strRepr(s string) string {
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

// truthy reports whether Python counts v as true.
func truthy(v any) bool {
	switch v := v.(type) {
	case *Object:
		return v.Len() > 0
	case []any:
		return len(v) > 0
	case string:
		return v != ""
	case Int:
		return v != "0"
	case float64:
		return v != 0
	case bool:
		return v
	}
	return false
}

// equal reports whether Python's == holds between a and b.
func equal(a, b any) bool {
	switch a := a.(type) {
	case *Object:
		b, ok := b.(*Object)
		if !ok || a.Len() != b.Len() {
			return false
		}
		for k, x := range a.m {
			y, ok := b.m[k]
			if !ok || !equal(x, y) {
				return false
			}
		}
		return true
	case []any:
		b, ok := b.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !equal(a[i], b[i]) {
				return false
			}
		}
		return true
	}
	return a == b
}

// text is the content of a file as Python reads it in text mode: valid UTF-8,
// with each "\r\n" or "\r" made "\n".
func text(data []byte, name string) (string, error) {
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%s: not UTF-8", name)
	}
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n"), nil
}
