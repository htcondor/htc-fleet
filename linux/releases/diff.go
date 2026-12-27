package releases

import (
	"encoding/base64"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Load reads a release as one value, with the texts of its files in place.
// path is a release directory, a signed release, or "none" for no release,
// which is an empty object. Signatures are not checked.
func Load(path string) (*Object, error) {
	if path == "none" {
		return NewObject(), nil
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		data, err := readText(path)
		if err != nil {
			return nil, err
		}
		v, err := Parse([]byte(data))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		found, ok := v.(*Object)
		if !ok {
			return nil, fmt.Errorf("%s is not a release", path)
		}
		if !found.Has("payload") {
			return found, nil
		}
		payload, ok := mustGet(found, "payload").(string)
		if !ok {
			return nil, fmt.Errorf("%s: the payload is not a string", path)
		}
		raw, err := base64.StdEncoding.DecodeString(strings.Map(base64Only, payload))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		inner, err := text(raw, path)
		if err != nil {
			return nil, err
		}
		v, err = Parse([]byte(inner))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if found, ok = v.(*Object); !ok {
			return nil, fmt.Errorf("%s is not a release", path)
		}
		return found, nil
	}
	data, err := readText(filepath.Join(path, "release.json"))
	if err != nil {
		return nil, err
	}
	v, err := Parse([]byte(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(path, "release.json"), err)
	}
	r, ok := v.(*Object)
	if !ok {
		return nil, fmt.Errorf("%s is not a release", path)
	}
	inline := func(holder *Object, key string) error {
		name, ok := strings.CutPrefix(holder.str(key), "@")
		if !ok {
			return nil
		}
		content, err := readText(filepath.Join(path, name))
		if err != nil {
			return err
		}
		holder.Set(key, content)
		return nil
	}
	if !r.Has("components") {
		return nil, fmt.Errorf("%s has no components", path)
	}
	for _, c := range objects(r.list("components")) {
		holders := [][2]any{{c, "seccomp"}, {c, "apparmor"}}
		if j := c.obj("docker_jobs"); j != nil {
			holders = append(holders, [2]any{j, "seccomp"})
		}
		for _, f := range objects(c.list("files")) {
			holders = append(holders, [2]any{f, "template"})
		}
		for _, h := range holders {
			if err := inline(h[0].(*Object), h[1].(string)); err != nil { //nolint:forcetypeassert // as made above
				return nil, err
			}
		}
	}
	return r, nil
}

// base64Only keeps the characters of base64, as Python's b64decode does.
func base64Only(r rune) rune {
	if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '/' || r == '=' {
		return r
	}
	return -1
}

// images are the images of the release's components, in order.
func images(r *Object) []string {
	set := map[string]bool{}
	for _, c := range objects(r.list("components")) {
		if v, ok := c.Get("image"); ok {
			set[pyStr(v)] = true
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// lines are the release as "where: value" lines, each of which says by itself
// what it is about. The images, which have been shown already, appear as
// IMAGE.
func lines(r *Object) []string {
	found := images(r)
	var out []string
	var walk func(where string, v any)
	walk = func(where string, v any) {
		switch v := v.(type) {
		case *Object:
			keys := slices.Clone(v.keys)
			slices.Sort(keys)
			for _, k := range keys {
				next := k
				if where != "" {
					next = where + "." + k
				}
				walk(next, v.m[k])
			}
		case []any:
			named := true
			for _, item := range v {
				if _, ok := item.(*Object); !ok {
					named = false
				}
			}
			for _, item := range v {
				if named {
					o := item.(*Object) //nolint:forcetypeassert // named says so
					name := "?"
					for _, k := range []string{"name", "target", "path"} {
						if x, ok := o.Get(k); ok && truthy(x) {
							name = pyStr(x)
							break
						}
					}
					walk(where+"["+name+"]", item)
				} else {
					out = append(out, where+": "+pyStr(item))
				}
			}
		default:
			text := pyStr(v)
			for i, image := range found {
				to := "IMAGE"
				if len(found) > 1 {
					to = fmt.Sprintf("IMAGE%d", i+1)
				}
				text = strings.ReplaceAll(text, image, to)
			}
			split := splitLines(text)
			if len(split) == 0 {
				split = []string{""}
			}
			for _, line := range split {
				out = append(out, where+": "+line)
			}
		}
	}
	top := NewObject()
	for _, k := range r.keys {
		if k != "name" && k != "version" && k != "epoch" {
			top.Set(k, r.m[k])
		}
	}
	walk("", top)
	return out
}

// splitLines splits s at line ends as Python's str.splitlines does.
func splitLines(s string) []string {
	var out []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
		case '\r':
			if i+1 < len(rs) && rs[i+1] == '\n' {
				out = append(out, string(rs[start:i]))
				i++
				start = i + 1
				continue
			}
		default:
			continue
		}
		out = append(out, string(rs[start:i]))
		start = i + 1
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

// Diff shows in Markdown what changes between two releases, for the person
// who approves the new one. old is empty for the first release.
func Diff(old, newer *Object) (string, error) {
	if old.Len() > 0 && !equal(mustGet(old, "name"), mustGet(newer, "name")) {
		return "", fmt.Errorf("these are different releases: %s and %s", pyStr(mustGet(old, "name")), pyStr(mustGet(newer, "name")))
	}
	for _, k := range []string{"name", "version", "epoch"} {
		if !newer.Has(k) {
			return "", fmt.Errorf("the new release has no %s", k)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## %s %s, epoch %s\n\n", pyStr(mustGet(newer, "name")), pyStr(mustGet(newer, "version")), pyStr(mustGet(newer, "epoch")))
	b.WriteString("| | Was | Will be |\n|---|---|---|\n")
	oldImages := strings.Join(images(old), "<br>")
	if oldImages == "" && old.Len() > 0 {
		oldImages = "none"
	}
	newImages := strings.Join(images(newer), "<br>")
	if newImages == "" {
		newImages = "none"
	}
	get := func(o *Object, key string) any {
		if v, ok := o.Get(key); ok {
			return v
		}
		return ""
	}
	rows := []struct {
		what      string
		was, will any
	}{
		{"Image", oldImages, newImages},
		{"Version", get(old, "version"), mustGet(newer, "version")},
		{"Epoch", get(old, "epoch"), mustGet(newer, "epoch")},
	}
	for _, row := range rows {
		was := "none"
		if truthy(row.was) {
			was = pyStr(row.was)
		}
		unchanged := ""
		if pyStr(row.was) == pyStr(row.will) {
			unchanged = " (unchanged)"
		}
		fmt.Fprintf(&b, "| %s | %s | %s%s |\n", row.what, was, pyStr(row.will), unchanged)
	}
	if old.Len() > 0 {
		lower, err := lessThan(mustGet(newer, "epoch"), mustGet(old, "epoch"))
		if err != nil {
			return "", err
		}
		if lower {
			b.WriteString("\n**Hosts that run the old release will refuse this one: its epoch is lower.**\n")
		}
	}
	changes := unifiedLines(lines(old), lines(newer), 0)
	counted := 0
	var shown []string
	for _, c := range changes {
		if c[0] != '@' {
			counted++
		}
		if !strings.HasPrefix(c, "@@") {
			shown = append(shown, c)
		}
	}
	fmt.Fprintf(&b, "\n%d lines differ apart from these.\n", counted)
	if len(changes) > 0 {
		fence := "````"
		fmt.Fprintf(&b, "\n%sdiff\n%s\n%s\n", fence, strings.Join(shown, "\n"), fence)
	}
	return b.String(), nil
}

// lessThan is Python's a < b for two epochs.
func lessThan(a, b any) (bool, error) {
	x, okx := number(a)
	y, oky := number(b)
	if !okx || !oky {
		return false, fmt.Errorf("an epoch is not a number: %s, %s", pyRepr(a), pyRepr(b))
	}
	return x.Cmp(y) < 0, nil
}

func number(v any) (*big.Rat, bool) {
	switch v := v.(type) {
	case Int:
		return new(big.Rat).SetString(string(v))
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return nil, false
		}
		return new(big.Rat).SetFloat64(v), true
	case bool:
		if v {
			return big.NewRat(1, 1), true
		}
		return new(big.Rat), true
	}
	return nil, false
}
