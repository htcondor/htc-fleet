package releases

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// section is a section of an INI file: its options in order.
type section struct {
	name string
	keys []string
	vals map[string]string
}

func (s *section) set(key, value string) {
	if _, ok := s.vals[key]; !ok {
		s.keys = append(s.keys, key)
	}
	s.vals[key] = value
}

// iniSpace reports whether Python's str.isspace holds for r.
func iniSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

func pyStrip(s string) string { return strings.TrimFunc(s, iniSpace) }

// readINI reads text as Python's configparser does with no interpolation,
// "#" for comments, empty lines that end values and names that keep their
// case. It returns the sections but DEFAULT, each with DEFAULT's options
// after its own.
func readINI(text string) ([]*section, error) {
	var sections []*section
	byName := map[string]*section{}
	defaults := &section{name: "DEFAULT", vals: map[string]string{}}
	values := map[*section]map[string][]string{}
	var errs []error

	var cur *section
	var opt string // the option whose value a deeper line continues
	indent := 0    // of the line that started it; never after an empty line
	added := map[string]bool{}
	lines := strings.SplitAfter(text, "\n")
	for n, line := range lines {
		if line == "" {
			continue
		}
		clean := strings.TrimRightFunc(pyStrip(line), iniSpace)
		if strings.HasPrefix(clean, "#") {
			clean = ""
		}
		if clean == "" {
			indent = math.MaxInt // an empty line ends the value
			continue
		}
		level := strings.IndexFunc(line, func(r rune) bool { return !iniSpace(r) })
		level = len([]rune(line[:level]))
		if cur != nil && opt != "" && level > indent {
			values[cur][opt] = append(values[cur][opt], clean)
			continue
		}
		indent = level
		if h, ok := header(clean); ok {
			switch {
			case byName[h] != nil:
				if added[h] {
					return nil, fmt.Errorf("line %d: section %s already exists", n+1, strRepr(h))
				}
				cur = byName[h]
			case h == "DEFAULT":
				cur = defaults
			default:
				cur = &section{name: h, vals: map[string]string{}}
				sections = append(sections, cur)
				byName[h] = cur
			}
			added[h] = true
			opt = ""
			continue
		}
		if cur == nil {
			return nil, fmt.Errorf("line %d: no section header: %s", n+1, strRepr(line))
		}
		at := strings.IndexAny(clean, "=:")
		if at < 0 {
			errs = append(errs, fmt.Errorf("line %d: %s", n+1, strRepr(line)))
			continue
		}
		name := strings.TrimRightFunc(clean[:at], iniSpace)
		if name == "" {
			errs = append(errs, fmt.Errorf("line %d: %s", n+1, strRepr(line)))
		}
		if added[cur.name+"\x00"+name] {
			return nil, fmt.Errorf("line %d: option %s in section %s already exists", n+1, strRepr(name), strRepr(cur.name))
		}
		added[cur.name+"\x00"+name] = true
		opt = name
		if values[cur] == nil {
			values[cur] = map[string][]string{}
		}
		cur.set(name, "")
		values[cur][name] = []string{pyStrip(clean[at+1:])}
	}
	for s, opts := range values {
		for name, parts := range opts {
			s.vals[name] = strings.TrimRightFunc(strings.Join(parts, "\n"), iniSpace)
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("parsing errors: %w", errors.Join(errs...))
	}
	for _, s := range sections {
		for _, k := range defaults.keys {
			if _, ok := s.vals[k]; !ok {
				s.set(k, defaults.vals[k])
			}
		}
	}
	return sections, nil
}

// header is the name in a section header: what is between the "[" that
// starts the line and its last "]".
func header(clean string) (string, bool) {
	if !strings.HasPrefix(clean, "[") {
		return "", false
	}
	end := strings.LastIndex(clean, "]")
	if end < 2 {
		return "", false
	}
	return clean[1:end], true
}

var knownKeys = []string{"default", "type", "pattern", "values", "range", "description", "reload"}

// Variables are the declarations of variables.info, as release.json has
// them. The file has the format of HTCondor's param_info.in.
func Variables(text string) (*Object, error) {
	sections, err := readINI(text)
	if err != nil {
		return nil, err
	}
	out := NewObject()
	for _, s := range sections {
		name, decl := s.name, s.vals
		var unknown []string
		for _, k := range s.keys {
			if !slices.Contains(knownKeys, k) {
				unknown = append(unknown, k)
			}
		}
		if len(unknown) > 0 {
			slices.Sort(unknown)
			return nil, fmt.Errorf("%s: unknown keys %s", name, pyRepr(unknown))
		}
		typ, ok := decl["type"]
		if !ok {
			return nil, fmt.Errorf("%s: no type", name)
		}
		v := NewObject("type", typ, "description", decl["description"])
		if values, ok := decl["values"]; ok {
			if typ != "string" {
				return nil, fmt.Errorf("%s: values= needs type=string", name)
			}
			typ = "enum"
			enum := []any{}
			for _, e := range strings.Split(values, ",") {
				enum = append(enum, e)
			}
			v.Set("type", typ)
			v.Set("enum", enum)
		}
		if pattern, ok := decl["pattern"]; ok {
			v.Set("pattern", pattern)
		}
		if r, ok := decl["range"]; ok {
			low, high, _ := strings.Cut(r, ",")
			for _, b := range []struct{ key, text string }{{"min", low}, {"max", high}} {
				if b.text == "" {
					continue
				}
				n, ok := pyInt(b.text)
				if !ok {
					return nil, fmt.Errorf("%s: invalid literal for int() with base 10: %s", name, strRepr(b.text))
				}
				v.Set(b.key, Int(n.String()))
			}
		}
		reload, ok := decl["reload"]
		if ok && reload != "true" && reload != "false" {
			return nil, fmt.Errorf("%s: reload= must be true or false", name)
		}
		if reload == "true" {
			v.Set("reload", true)
		}
		if def, ok := decl["default"]; ok {
			if typ == "int" {
				n, err := Integer(def)
				if err != nil {
					return nil, err
				}
				def = n.String()
			}
			v.Set("default", def)
		}
		out.Set(name, v)
	}
	return out, nil
}

var pyIntRE = regexp.MustCompile(`^[+-]?[0-9](?:_?[0-9])*$`)

// pyInt reads s as Python's int() reads a string.
func pyInt(s string) (*big.Int, bool) {
	s = pyStrip(s)
	if !pyIntRE.MatchString(s) {
		return nil, false
	}
	return new(big.Int).SetString(strings.ReplaceAll(strings.TrimPrefix(s, "+"), "_", ""), 10)
}
