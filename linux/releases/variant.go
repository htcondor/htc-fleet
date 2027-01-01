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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A variant file, NAME.json, makes the release NAME from a base and changes
// to it:
//
//	{
//	  "base": "chtc-wsl",
//	  "include": ["chtc-spark-vpn"],
//	  "components": [{"name": "ep", "gpus": false}]
//	}
//
// base is another variant, by name, or a release file such as release.json,
// whose settings are declared beside it in variables.info (for release.json)
// or NAME.variables.info (for NAME.json). include applies the changes of
// other variants, by name, without their bases, before the file's own. A name
// is looked up in the directory of the file that gives it, then in the
// source's variants directory; a release file in that directory, then in the
// source.
//
// The rest of the file has the shape of release.json, and changes it as a
// JSON merge patch (RFC 7386) does: an object changes the object it is set
// on, null removes a field, and any other value replaces what was there,
// lists included. Lists of named things are the exception, and so are the
// variables: their entries are matched by name, and one that matches nothing
// is an error. The names are the components' and networks' "name", mounts'
// "target", files' "path" and jobs' binds' "path". An entry changes the one
// of its name, or, with one of these fields:
//
//	"$add": true      adds it, at the end unless placed; an error if it exists
//	"$replace": true  replaces it whole
//	"$remove": true   removes it, and has no other fields
//	"$before": NAME   places it, added or not, before NAME
//	"$after": NAME    places it after NAME
//
// Variables, which have no order, take $add, $replace and $remove.
// "$comment" is ignored in any object. A variant's file names its release;
// it may not set name, version, epoch, minimum_version or
// zygote_minimum_version.

// keyed are the lists of named things, by where they are, and the field
// that names each.
var keyed = map[string]string{
	"components":                   "name",
	"networks":                     "name",
	"components.mounts":            "target",
	"components.files":             "path",
	"components.docker_jobs.binds": "path",
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// VariantsDir is the directory of the source's own variants.
func VariantsDir(source string) string { return filepath.Join(source, "variants") }

// VariantFiles are the variant files in dir, in order.
func VariantFiles(dir string) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err == nil && len(paths) == 0 {
		err = fmt.Errorf("%s has no variants", dir)
	}
	return paths, err
}

// VariantName is the name of the release that the variant file at path
// makes.
func VariantName(path string) string { return strings.TrimSuffix(filepath.Base(path), ".json") }

// variantPath is the file of the variant that ref names: a path if it has a
// "/" or ends in .json, otherwise the name of one of the source's variants.
func variantPath(ref, source string) (string, error) {
	if ref == "" {
		ref = "chtc-spark"
	}
	if strings.ContainsRune(ref, os.PathSeparator) || strings.ContainsRune(ref, '/') || strings.HasSuffix(ref, ".json") {
		return ref, nil
	}
	if !nameRE.MatchString(ref) {
		return "", &UsageError{fmt.Sprintf("bad variant name %q", ref)}
	}
	return filepath.Join(VariantsDir(source), ref+".json"), nil
}

// variant is a variant file, read.
type variant struct {
	path    string
	base    string
	include []string
	changes map[string]any
}

// builder makes a release from a variant.
type builder struct {
	o         Options
	usesImage bool
	// dirs are where the release's files are looked for, in order: the
	// directories of its variants and its release file.
	dirs     []string
	visiting map[string]bool
}

// read reads a source of the release, filling in the image and version.
func (b *builder) read(path string) ([]byte, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the release's own sources
	if err != nil {
		return nil, err
	}
	if bytes.Contains(data, []byte("@IMAGE@")) {
		b.usesImage = true
	}
	return []byte(strings.NewReplacer("@IMAGE@", b.o.Image, "@VERSION@", b.o.Version).Replace(string(data))), nil
}

func (b *builder) addDir(dir string) {
	if !slices.Contains(b.dirs, dir) {
		b.dirs = append(b.dirs, dir)
	}
}

// enter notes that path is being read, refusing a cycle.
func (b *builder) enter(path string) (func(), error) {
	key, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if b.visiting[key] {
		return nil, fmt.Errorf("%s: a variant is its own base or include", path)
	}
	b.visiting[key] = true
	return func() { delete(b.visiting, key) }, nil
}

// find is the file that ref, given in the file from, names: a variant, or a
// release file if ref ends in .json.
func (b *builder) find(ref, from string) (string, error) {
	file, dirs := ref+".json", []string{filepath.Dir(from), VariantsDir(b.o.Source)}
	if strings.HasSuffix(ref, ".json") {
		file, dirs = ref, []string{filepath.Dir(from), b.o.Source}
	}
	if !nameRE.MatchString(strings.TrimSuffix(ref, ".json")) {
		return "", fmt.Errorf("%s: bad name %q", from, ref)
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, file)
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("%s: no %s in %s", from, file, strings.Join(slices.Compact(dirs), " or "))
}

// parseJSON reads a JSON object, keeping the text of its numbers.
func parseJSON(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("more than one JSON value")
	}
	if v == nil {
		return nil, errors.New("not an object")
	}
	return v, nil
}

// readVariant reads the variant file at path.
func (b *builder) readVariant(path string) (*variant, error) {
	data, err := b.read(path)
	if err != nil {
		return nil, err
	}
	doc, err := parseJSON(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	v := &variant{path: path, changes: doc}
	if base, ok := doc["base"].(string); ok && base != "" {
		v.base = base
	} else {
		return nil, fmt.Errorf("%s: no base", path)
	}
	if inc, ok := doc["include"]; ok {
		list, _ := inc.([]any) //nolint:errcheck // not a list is refused below
		for _, x := range list {
			if s, ok := x.(string); ok {
				v.include = append(v.include, s)
			}
		}
		if len(v.include) != len(list) || list == nil {
			return nil, fmt.Errorf("%s: include is not a list of names", path)
		}
	}
	for _, k := range []string{"name", "version", "epoch", "minimum_version", "zygote_minimum_version"} {
		if _, ok := doc[k]; ok {
			return nil, fmt.Errorf("%s: a variant may not set %s", path, k)
		}
	}
	delete(doc, "base")
	delete(doc, "include")
	return v, nil
}

// variant is the release that the variant file at path makes, as JSON.
func (b *builder) variant(path string) (map[string]any, error) {
	leave, err := b.enter(path)
	if err != nil {
		return nil, err
	}
	defer leave()
	v, err := b.readVariant(path)
	if err != nil {
		return nil, err
	}
	b.addDir(filepath.Dir(path))
	basePath, err := b.find(v.base, path)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if strings.HasSuffix(v.base, ".json") {
		doc, err = b.releaseFile(basePath)
	} else {
		doc, err = b.variant(basePath)
	}
	if err != nil {
		return nil, err
	}
	return doc, b.apply(doc, v)
}

// apply makes the changes of v, and of the variants it includes, to doc.
func (b *builder) apply(doc map[string]any, v *variant) error {
	for _, ref := range v.include {
		path, err := b.find(ref, v.path)
		if err != nil {
			return err
		}
		if strings.HasSuffix(ref, ".json") {
			return fmt.Errorf("%s: include %s: not a variant", v.path, ref)
		}
		leave, err := b.enter(path)
		if err != nil {
			return err
		}
		iv, err := b.readVariant(path)
		if err == nil {
			b.addDir(filepath.Dir(path))
			err = b.apply(doc, iv)
		}
		leave()
		if err != nil {
			return err
		}
	}
	if err := merge(doc, v.changes, "", ""); err != nil {
		return fmt.Errorf("%s: %w", v.path, err)
	}
	return nil
}

// releaseFile is the release file at path, with its variables, as JSON.
func (b *builder) releaseFile(path string) (map[string]any, error) {
	data, err := b.read(path)
	if err != nil {
		return nil, err
	}
	if _, _, err := decode(data); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	doc, err := parseJSON(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	info := strings.TrimSuffix(filepath.Base(path), ".json") + ".variables.info"
	if filepath.Base(path) == "release.json" {
		info = "variables.info"
	}
	infoPath := filepath.Join(filepath.Dir(path), info)
	text, err := b.read(infoPath)
	if err != nil {
		return nil, err
	}
	vars, err := Variables(string(text))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", infoPath, err)
	}
	if len(vars) > 0 {
		encoded, err := json.Marshal(vars)
		if err != nil {
			return nil, err
		}
		if doc["variables"], err = parseJSON(encoded); err != nil {
			return nil, err
		}
	}
	b.addDir(filepath.Dir(path))
	return doc, nil
}

// at is where a field is, for errors: at, then field.
func at(where, field string) string {
	if where == "" {
		return field
	}
	return where + "." + field
}

// merge makes the changes of patch to dst. schema is where dst is, without
// names, as keyed has it; where is the same with names, for errors.
func merge(dst, patch map[string]any, schema, where string) error {
	for _, k := range slices.Sorted(maps.Keys(patch)) {
		pv := patch[k]
		if k == "$comment" {
			continue
		}
		if strings.HasPrefix(k, "$") {
			return fmt.Errorf("%s: %s is only for an entry of a list of named things", at(where, k), k)
		}
		s, w := at(schema, k), at(where, k)
		old, exists := dst[k]
		if !exists {
			// The release is read with encoding/json, which takes either
			// spelling: both would be kept, and only one would count.
			for dk := range dst {
				if strings.EqualFold(dk, k) {
					return fmt.Errorf("%s: the field is %s", w, dk)
				}
			}
		}
		if pv == nil {
			if !exists {
				return fmt.Errorf("%s: nothing to remove", w)
			}
			delete(dst, k)
			continue
		}
		var err error
		switch pm, isObject := pv.(map[string]any); {
		case s == "variables":
			dst[k], err = mergeVariables(old, pv, w)
		case keyed[s] != "":
			dst[k], err = mergeList(old, pv, s, w, keyed[s])
		case isObject && !exists:
			m := map[string]any{}
			err = merge(m, pm, s, w)
			dst[k] = m
		case isObject:
			om, ok := old.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: not an object", w)
			}
			err = merge(om, pm, s, w)
		default:
			dst[k], err = plain(pv, w)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// plain is v without "$comment", refusing any other "$" field.
func plain(v any, where string) (any, error) {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			if k == "$comment" {
				continue
			}
			if strings.HasPrefix(k, "$") {
				return nil, fmt.Errorf("%s: %s is only for an entry of a list of named things", at(where, k), k)
			}
			for ok := range out {
				if strings.EqualFold(ok, k) {
					return nil, fmt.Errorf("%s: both %s and %s", at(where, k), ok, k)
				}
			}
			var err error
			if out[k], err = plain(v[k], at(where, k)); err != nil {
				return nil, err
			}
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			var err error
			if out[i], err = plain(x, where); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return v, nil
}

// entry is an entry of a list of named things, or of the variables, with
// its directives taken out.
type entry struct {
	add, replace, remove bool
	before, after        string
	fields               map[string]any
}

func readEntry(v map[string]any, where string, ordered bool) (*entry, error) {
	e := &entry{fields: map[string]any{}}
	for k, x := range v {
		var ok bool
		switch k {
		case "$add":
			e.add, ok = x.(bool)
		case "$replace":
			e.replace, ok = x.(bool)
		case "$remove":
			e.remove, ok = x.(bool)
		case "$before":
			e.before, ok = x.(string)
			ok = ok && ordered
		case "$after":
			e.after, ok = x.(string)
			ok = ok && ordered
		case "$comment":
			ok = true
		default:
			if strings.HasPrefix(k, "$") {
				return nil, fmt.Errorf("%s: unknown %s", where, k)
			}
			e.fields[k], ok = x, true
		}
		if !ok {
			return nil, fmt.Errorf("%s: bad %s", where, k)
		}
	}
	n := 0
	for _, b := range []bool{e.add, e.replace, e.remove} {
		if b {
			n++
		}
	}
	switch {
	case n > 1:
		return nil, fmt.Errorf("%s: more than one of $add, $replace and $remove", where)
	case e.before != "" && e.after != "":
		return nil, fmt.Errorf("%s: both $before and $after", where)
	case e.remove && (e.before != "" || e.after != ""):
		return nil, fmt.Errorf("%s: $remove with $before or $after", where)
	}
	return e, nil
}

// mergeList makes the changes of the entries of patch to the list old.
func mergeList(old, patch any, schema, where, key string) (any, error) {
	entries, ok := patch.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: not a list", where)
	}
	list, ok := old.([]any)
	if old != nil && !ok {
		return nil, fmt.Errorf("%s: not a list", where)
	}
	index := func(name string) int {
		return slices.IndexFunc(list, func(x any) bool {
			m, _ := x.(map[string]any) //nolint:errcheck // not an object matches nothing
			return m[key] == name
		})
	}
	for _, raw := range entries {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: an entry is not an object", where)
		}
		name, ok := m[key].(string)
		if !ok || name == "" {
			return nil, fmt.Errorf("%s: an entry has no %s", where, key)
		}
		w := where + "[" + name + "]"
		e, err := readEntry(m, w, true)
		if err != nil {
			return nil, err
		}
		i := index(name)
		var item any
		switch {
		case e.add && i >= 0:
			return nil, fmt.Errorf("%s: $add, but it is there already", w)
		case e.add || e.replace:
			if !e.add && i < 0 {
				return nil, fmt.Errorf("%s: none to replace", w)
			}
			if item, err = plain(e.fields, w); err != nil {
				return nil, err
			}
		case i < 0:
			return nil, fmt.Errorf("%s: none to change; $add adds one", w)
		case e.remove:
			if len(e.fields) > 1 {
				return nil, fmt.Errorf("%s: $remove with other fields", w)
			}
			list = slices.Delete(list, i, i+1)
			continue
		default:
			cur, ok := list[i].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s: not an object", w)
			}
			delete(e.fields, key)
			if err := merge(cur, e.fields, schema, w); err != nil {
				return nil, err
			}
			item = cur
		}
		if i >= 0 {
			list = slices.Delete(list, i, i+1)
		} else {
			i = len(list)
		}
		if place := e.before + e.after; place != "" {
			if i = index(place); i < 0 {
				return nil, fmt.Errorf("%s: no %s to place it beside", w, place)
			}
			if e.after != "" {
				i++
			}
		}
		list = slices.Insert(list, i, item)
	}
	return list, nil
}

// mergeVariables makes the changes of patch to the variables old.
func mergeVariables(old, patch any, where string) (any, error) {
	changes, ok := patch.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: not an object", where)
	}
	vars, ok := old.(map[string]any)
	if old == nil {
		vars = map[string]any{}
	} else if !ok {
		return nil, fmt.Errorf("%s: not an object", where)
	}
	for _, name := range slices.Sorted(maps.Keys(changes)) {
		w := where + "[" + name + "]"
		m, ok := changes[name].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: not an object; $remove removes it", w)
		}
		e, err := readEntry(m, w, false)
		if err != nil {
			return nil, err
		}
		cur, exists := vars[name]
		switch {
		case e.add && exists:
			return nil, fmt.Errorf("%s: $add, but it is there already", w)
		case !e.add && !exists:
			return nil, fmt.Errorf("%s: none to change; $add adds one", w)
		case e.remove:
			if len(e.fields) > 0 {
				return nil, fmt.Errorf("%s: $remove with other fields", w)
			}
			delete(vars, name)
		case e.add || e.replace:
			if vars[name], err = plain(e.fields, w); err != nil {
				return nil, err
			}
		default:
			cm, ok := cur.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s: not an object", w)
			}
			if err := merge(cm, e.fields, "variable", w); err != nil {
				return nil, err
			}
		}
	}
	return vars, nil
}
