// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package releases

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/htcondor/htc-fleet/release"
)

// Variables are the declarations of variables.info, as release.json has
// them. The file has the format of HTCondor's param_info.in: a section
// "[NAME]" for each variable, then its "key=value" lines. Lines that start
// with "#" are comments.
func Variables(text string) (map[string]release.Variable, error) {
	out := map[string]release.Variable{}
	var name string
	var decl map[string]string
	finish := func() error {
		if decl == nil {
			return nil
		}
		v, err := variable(decl)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		out[name] = v
		return nil
	}
	for n, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") && len(line) > 2:
			if err := finish(); err != nil {
				return nil, err
			}
			name, decl = line[1:len(line)-1], map[string]string{}
			if _, ok := out[name]; ok {
				return nil, fmt.Errorf("line %d: [%s] again", n+1, name)
			}
		default:
			key, value, ok := strings.Cut(line, "=")
			key = strings.TrimSpace(key)
			if !ok || key == "" || decl == nil {
				return nil, fmt.Errorf("line %d: not [NAME] or key=value: %q", n+1, line)
			}
			if _, ok := decl[key]; ok {
				return nil, fmt.Errorf("line %d: %s again in [%s]", n+1, key, name)
			}
			decl[key] = strings.TrimSpace(value)
		}
	}
	if err := finish(); err != nil {
		return nil, err
	}
	return out, nil
}

var knownKeys = []string{"default", "type", "pattern", "values", "range", "description", "reload"}

// variable is the declaration of one variable.
func variable(decl map[string]string) (release.Variable, error) {
	for _, k := range slices.Sorted(maps.Keys(decl)) {
		if !slices.Contains(knownKeys, k) {
			return release.Variable{}, fmt.Errorf("unknown key %s", k)
		}
	}
	v := release.Variable{Type: decl["type"], Description: decl["description"], Pattern: decl["pattern"]}
	if v.Type == "" {
		return v, errors.New("no type")
	}
	if values, ok := decl["values"]; ok {
		if v.Type != "string" {
			return v, errors.New("values= needs type=string")
		}
		v.Type, v.Enum = "enum", strings.Split(values, ",")
	}
	if r, ok := decl["range"]; ok {
		low, high, _ := strings.Cut(r, ",")
		for _, b := range []struct {
			text string
			to   **int64
		}{{low, &v.Min}, {high, &v.Max}} {
			if b.text = strings.TrimSpace(b.text); b.text == "" {
				continue
			}
			n, err := strconv.ParseInt(b.text, 10, 64)
			if err != nil {
				return v, fmt.Errorf("range=: %w", err)
			}
			*b.to = &n
		}
	}
	switch decl["reload"] {
	case "", "false":
	case "true":
		v.Reload = true
	default:
		return v, errors.New("reload= must be true or false")
	}
	if def, ok := decl["default"]; ok {
		if v.Type == "int" {
			n, err := Integer(def)
			if err != nil {
				return v, err
			}
			def = strconv.FormatInt(n, 10)
		}
		v.Default = &def
	}
	return v, nil
}

var unitRE = regexp.MustCompile(`(?i)\$\((minute|hour)\)`)

// Integer is an int setting's value as HTCondor's param_integer reads it:
// whole numbers with + - * and parentheses, $(MINUTE) and $(HOUR).
func Integer(text string) (int64, error) {
	expr := unitRE.ReplaceAllStringFunc(text, func(unit string) string {
		if strings.EqualFold(unit, "$(MINUTE)") {
			return "60"
		}
		return "3600"
	})
	p := &intParser{s: expr}
	v, err := p.sum()
	if err == nil && p.peek() != 0 {
		err = fmt.Errorf("unexpected %q", p.s)
	}
	if err != nil {
		return 0, fmt.Errorf("%q is not an integer: %w", text, err)
	}
	return v, nil
}

// intParser reads an integer expression from s, which it consumes.
type intParser struct{ s string }

// peek is the next byte that is not white space, or 0 at the end.
func (p *intParser) peek() byte {
	p.s = strings.TrimLeft(p.s, " \t")
	if p.s == "" {
		return 0
	}
	return p.s[0]
}

// sum is product (("+" | "-") product)*.
func (p *intParser) sum() (int64, error) {
	v, err := p.product()
	for op := p.peek(); err == nil && (op == '+' || op == '-'); op = p.peek() {
		p.s = p.s[1:]
		var w int64
		if w, err = p.product(); err == nil && op == '-' {
			w, err = negate(w)
		}
		if err == nil {
			v, err = add(v, w)
		}
	}
	return v, err
}

// product is unary ("*" unary)*.
func (p *intParser) product() (int64, error) {
	v, err := p.unary()
	for err == nil && p.peek() == '*' {
		p.s = p.s[1:]
		var w int64
		if w, err = p.unary(); err == nil {
			v, err = multiply(v, w)
		}
	}
	return v, err
}

var errRange = errors.New("out of range")

func negate(v int64) (int64, error) {
	if v == math.MinInt64 {
		return 0, errRange
	}
	return -v, nil
}

func add(a, b int64) (int64, error) {
	if b > 0 && a > math.MaxInt64-b || b < 0 && a < math.MinInt64-b {
		return 0, errRange
	}
	return a + b, nil
}

func multiply(a, b int64) (int64, error) {
	if a == 0 || b == 0 {
		return 0, nil
	}
	if c := a * b; c/b == a && (a != -1 || b != math.MinInt64) && (b != -1 || a != math.MinInt64) {
		return c, nil
	}
	return 0, errRange
}

// unary is "-" unary, a sum in parentheses, or a whole number.
func (p *intParser) unary() (int64, error) {
	switch c := p.peek(); {
	case c == '-':
		p.s = p.s[1:]
		v, err := p.unary()
		if err != nil {
			return 0, err
		}
		return negate(v)
	case c == '(':
		p.s = p.s[1:]
		v, err := p.sum()
		if err == nil && p.peek() != ')' {
			err = errors.New("( is not closed")
		}
		if err == nil {
			p.s = p.s[1:]
		}
		return v, err
	case c >= '0' && c <= '9':
		end := strings.IndexFunc(p.s, func(r rune) bool { return r < '0' || r > '9' })
		if end < 0 {
			end = len(p.s)
		}
		digits := p.s[:end]
		p.s = p.s[end:]
		return strconv.ParseInt(digits, 10, 64)
	case c == 0:
		return 0, errors.New("unexpected end")
	}
	return 0, fmt.Errorf("unexpected %q", p.s)
}
