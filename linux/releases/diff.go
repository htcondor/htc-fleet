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
	"slices"
	"strconv"
	"strings"

	"github.com/htcondor/htc-fleet/release"
)

// Load reads a release as JSON values, with the texts of its files in place,
// as it is signed. path is a release directory, a signed release, or "none"
// for no release, which is empty. Signatures are not checked.
func Load(path string) (map[string]any, error) {
	if path == "none" {
		return map[string]any{}, nil
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		data, err := loadDir(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return parse(data)
	}
	data, err := os.ReadFile(path) //nolint:gosec // the release that the user names
	if err != nil {
		return nil, err
	}
	r, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if _, ok := r["payload"]; !ok {
		return r, nil
	}
	var signed release.SignedFile
	if err := json.Unmarshal(data, &signed); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if r, err = parse(signed.Payload); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// The oldest htc-zygote that runs the release is signed beside it.
	if signed.Requirements != nil {
		var q release.Requirements
		if err := json.Unmarshal(signed.Requirements.Payload, &q); err != nil {
			return nil, fmt.Errorf("%s: requirements: %w", path, err)
		}
		r["min_zygote"] = q.MinZygote
	}
	return r, nil
}

// parse reads a JSON object, keeping the text of its numbers.
func parse(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var r map[string]any
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("not a release: %w", err)
	}
	if r == nil {
		return nil, errors.New("not a release: null")
	}
	return r, nil
}

// loadDir is the release in a release directory as htc-release sign signs it,
// with the oldest htc-zygote that runs it, which is signed beside it.
func loadDir(dir string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }() //nolint:errcheck // only read
	data, err := root.ReadFile("release.json")
	if err != nil {
		return nil, err
	}
	r, minZygote, err := decode(data)
	if err != nil {
		return nil, err
	}
	err = inline(r, func(name string) (string, error) {
		content, err := root.ReadFile(name)
		return string(content), err
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(written{r, minZygote})
}

// text is a JSON value as the difference shows it.
func text(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		return strconv.FormatBool(v)
	case nil:
		return "null"
	}
	data, _ := json.Marshal(v) //nolint:errcheck // values read from JSON
	return string(data)
}

// truthy reports whether v is set to something other than "", 0 or false.
func truthy(v any) bool {
	switch v := v.(type) {
	case string:
		return v != ""
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	case bool:
		return v
	case nil:
		return false
	}
	return true
}

// images are the images of the release's components, sorted.
func images(r map[string]any) []string {
	var out []string
	components, _ := r["components"].([]any) //nolint:errcheck // none is no images
	for _, c := range components {
		if c, ok := c.(map[string]any); ok {
			if image, ok := c["image"]; ok && !slices.Contains(out, text(image)) {
				out = append(out, text(image))
			}
		}
	}
	slices.Sort(out)
	return out
}

// lines are the release as "where: value" lines, each of which says by itself
// what it is about. The images, which have been shown already, appear as
// IMAGE.
func lines(r map[string]any) []string {
	found := images(r)
	replace := []string{}
	for i, image := range found {
		to := "IMAGE"
		if len(found) > 1 {
			to = fmt.Sprintf("IMAGE%d", i+1)
		}
		replace = append(replace, image, to)
	}
	images := strings.NewReplacer(replace...)
	var out []string
	var walk func(where string, v any)
	walk = func(where string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(v)) {
				if where != "" {
					walk(where+"."+k, v[k])
				} else if !slices.Contains(shownApart, k) {
					walk(k, v[k])
				}
			}
		case []any:
			named := !slices.ContainsFunc(v, func(item any) bool { _, ok := item.(map[string]any); return !ok })
			for _, item := range v {
				if !named {
					out = append(out, where+": "+text(item))
					continue
				}
				name := "?"
				o := item.(map[string]any) //nolint:forcetypeassert // named says so
				for _, k := range []string{"name", "target", "path"} {
					if truthy(o[k]) {
						name = text(o[k])
						break
					}
				}
				walk(where+"["+name+"]", item)
			}
		default:
			// A text that ends with a line break has an empty last line, so
			// that a change of the line breaks at its end shows.
			for _, line := range strings.Split(images.Replace(text(v)), "\n") {
				out = append(out, where+": "+line)
			}
		}
	}
	walk("", r)
	return out
}

// shownApart are the fields of a release that Diff shows in its table, not
// among the lines.
var shownApart = []string{"name", "version", "epoch", "minimum_version", "zygote_minimum_version"}

// Diff shows in Markdown what changes between two releases, for the person
// who approves the new one. old is empty for the first release.
func Diff(old, newer map[string]any) (string, error) {
	if len(old) > 0 && text(old["name"]) != text(newer["name"]) {
		return "", fmt.Errorf("these are different releases: %s and %s", text(old["name"]), text(newer["name"]))
	}
	for _, k := range []string{"name", "version", "epoch"} {
		if _, ok := newer[k]; !ok {
			return "", fmt.Errorf("the new release has no %s", k)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## %s %s, epoch %s\n\n", text(newer["name"]), text(newer["version"]), text(newer["epoch"]))
	b.WriteString("| | Was | Will be |\n|---|---|---|\n")
	oldImages := strings.Join(images(old), "<br>")
	if oldImages == "" && len(old) > 0 {
		oldImages = "none"
	}
	newImages := strings.Join(images(newer), "<br>")
	if newImages == "" {
		newImages = "none"
	}
	type row struct {
		what      string
		was, will any
	}
	rows := []row{
		{"Image", oldImages, newImages},
		{"Version", old["version"], newer["version"]},
		{"Epoch", old["epoch"], newer["epoch"]},
	}
	for _, m := range []struct{ what, key string }{{"Minimum version", "minimum_version"}, {"Minimum htc-zygote version", "zygote_minimum_version"}} {
		if will := newer[m.key]; truthy(old[m.key]) || truthy(will) {
			if !truthy(will) {
				will = "none"
			}
			rows = append(rows, row{m.what, old[m.key], will})
		}
	}
	for _, row := range rows {
		was := "none"
		if truthy(row.was) {
			was = text(row.was)
		}
		unchanged := ""
		if row.was != nil && text(row.was) == text(row.will) {
			unchanged = " (unchanged)"
		}
		fmt.Fprintf(&b, "| %s | %s | %s%s |\n", row.what, was, text(row.will), unchanged)
	}
	if len(old) > 0 {
		was, errOld := strconv.ParseFloat(text(old["epoch"]), 64)
		will, errNew := strconv.ParseFloat(text(newer["epoch"]), 64)
		if errOld != nil || errNew != nil {
			return "", fmt.Errorf("an epoch is not a number: %s, %s", text(old["epoch"]), text(newer["epoch"]))
		}
		if will < was {
			b.WriteString("\n**Hosts that run the old release will refuse this one: its epoch is lower.**\n")
		}
	}
	changes := changed(lines(old), lines(newer))
	fmt.Fprintf(&b, "\n%d lines differ apart from these.\n", len(changes))
	if len(changes) > 0 {
		fmt.Fprintf(&b, "\n````diff\n%s\n````\n", strings.Join(changes, "\n"))
	}
	return b.String(), nil
}

// changed are the lines that a longest common subsequence of a and b leaves
// out: those of a with "-" before them and those of b with "+", in order.
// Where lines are replaced, those of a come first.
func changed(a, b []string) []string {
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	// common[i][j] is the length of the longest common subsequence of a[i:]
	// and b[j:].
	common := make([][]int, len(a)+1)
	for i := range common {
		common[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				common[i][j] = common[i+1][j+1] + 1
			} else {
				common[i][j] = max(common[i+1][j], common[i][j+1])
			}
		}
	}
	var out, added []string
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			out, added = append(out, added...), nil
			i, j = i+1, j+1
		case j == len(b) || i < len(a) && common[i+1][j] >= common[i][j+1]:
			out = append(out, "-"+a[i])
			i++
		default:
			added = append(added, "+"+b[j])
			j++
		}
	}
	return append(out, added...)
}
