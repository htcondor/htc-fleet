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
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/policy"
	"github.com/htcondor/htc-fleet/release"
)

var update = flag.Bool("update", false, "rewrite testdata/rendered from the variants")

// TestTheVariantsAsRendered: each variant renders as testdata/rendered has
// it, byte for byte. For the five that f29a0b4c rendered with Go, that is
// what it rendered. go test -update rewrites them.
func TestTheVariantsAsRendered(t *testing.T) {
	paths, err := VariantFiles("../release/variants")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, path := range paths {
		name := VariantName(path)
		names = append(names, name)
		r, err := Build(Options{Image: testImages[0], Version: "1.2", Epoch: 3, Variant: path, Source: "../release", Files: "../files"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := r.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		var files strings.Builder
		for _, f := range slices.Sorted(maps.Keys(r.Files)) {
			fmt.Fprintf(&files, "%x  %s\n", sha256.Sum256([]byte(r.Files[f])), f)
		}
		for ext, got := range map[string]string{".json": string(r.Bytes()), ".files": files.String()} {
			golden := filepath.Join("testdata", "rendered", name+ext)
			if *update {
				if err := os.WriteFile(golden, []byte(got), 0o666); err != nil { //nolint:gosec // the test's own files
					t.Fatal(err)
				}
				continue
			}
			want, err := os.ReadFile(golden) //nolint:gosec // the test's own files
			if err != nil {
				t.Errorf("%s: %v; go test -update writes it", name, err)
				continue
			}
			if got != string(want) {
				t.Errorf("%s renders other than %s; go test -update rewrites it", name, golden)
			}
		}
	}
	for _, want := range []string{"chtc-mac", "chtc-spark", "chtc-spark-vpn", "chtc-wsl", "chtc-wsl-nogpu", "chtc-wsl-vpn"} {
		if !slices.Contains(names, want) {
			t.Errorf("no variant %s", want)
		}
	}
}

func TestTheWSLReleaseWithoutTheGPU(t *testing.T) {
	_, rel := write(t, testImages[0], "chtc-wsl-nogpu")
	_, wsl := write(t, testImages[0], "chtc-wsl")
	eq(t, rel["name"], "chtc-wsl-nogpu")
	eq(t, having(rel, func(c m) bool { return truth(c["gpus"]) || truth(obj(c["docker_jobs"])["gpus"]) }), []string{})
	// It is chtc-wsl otherwise.
	for _, c := range components(wsl) {
		delete(c, "gpus")
		if j := obj(c["docker_jobs"]); j != nil {
			delete(j, "gpus")
		}
	}
	wsl["name"] = rel["name"]
	eq(t, rel, wsl)

	// A machine that allows no GPU takes it, and refuses chtc-wsl for the GPU.
	p, err := policy.Default()
	if err != nil {
		t.Fatal(err)
	}
	p.GPUs = false
	gpuRefusals := func(variant string) []string {
		r, err := Build(options(testImages[0], variant))
		if err != nil {
			t.Fatal(err)
		}
		typed, err := r.Typed()
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, err := range p.Refusals(typed, nil) {
			if strings.Contains(err.Error(), "GPU") {
				out = append(out, err.Error())
			}
		}
		return out
	}
	eq(t, gpuRefusals("chtc-wsl-nogpu"), []string{})
	if len(gpuRefusals("chtc-wsl")) == 0 {
		t.Error("chtc-wsl asks for no GPU")
	}
}

// variantDir writes variant files into a directory of their own, as another
// repository would have them, and returns it.
func variantDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// buildVariant builds the variant x.json, which is text, beside files.
func buildVariant(t *testing.T, text string, files map[string]string) (*Release, error) {
	t.Helper()
	all := map[string]string{"x.json": text}
	maps.Copy(all, files)
	dir := variantDir(t, all)
	o := options(testImages[0], filepath.Join(dir, "x.json"))
	r, err := Build(o)
	if err == nil {
		err = r.Validate()
	}
	return r, err
}

func TestAVariantOutsideTheSource(t *testing.T) {
	r, err := buildVariant(t, `{
		"base": "chtc-wsl",
		"$comment": "ignored",
		"components": [
			{"name": "ep", "pids_limit": 2048, "files": [
				{"path": "condor.d/90-release.conf", "$comment": "ignored"},
				{"$add": true, "$after": "condor.d/90-release.conf", "path": "condor.d/95-site.conf", "template": "@site.conf"}
			]},
			{"name": "cache", "$remove": true}
		],
		"variables": {"StartIdleTime": {"default": "60"}}
	}`, map[string]string{"site.conf": "SITE = @VERSION@\n"})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, r.Name(), "x")
	var names []string
	for _, c := range r.Release.Components {
		names = append(names, c.Name)
	}
	eq(t, names, []string{"guard", "watch", "ep"})
	ep := r.Release.Components[2]
	eq(t, ep.PidsLimit, 2048)
	eq(t, ep.Files[len(ep.Files)-3:], []release.File{
		{Path: "condor.d/90-release.conf", Template: "@ep.release.conf"},
		{Path: "condor.d/95-site.conf", Template: "@site.conf"},
		{Path: "condor.d/91-users.conf", Template: "@ep.users.conf"},
	})
	eq(t, r.Files["site.conf"], "SITE = 1.2\n")
	eq(t, *r.Release.Variables["StartIdleTime"].Default, "60")
	// The rest is chtc-wsl's.
	eq(t, r.Release.Host, "wsl")
	eq(t, *r.Release.Variables["RESERVED_MEMORY"].Default, "4096")
}

func TestAVariantReplacesAndPlaces(t *testing.T) {
	r, err := buildVariant(t, `{
		"base": "chtc-spark",
		"networks": [{"name": "chtc-jobs", "$replace": true, "driver": "bridge", "after": "guard"}],
		"components": [
			{"name": "watch", "$before": "guard", "mounts": [{"target": "/host/dev", "$remove": true}]},
			{"name": "cache", "dns": ["192.0.2.1"]}
		]
	}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, r.Release.Networks[1], release.Network{Name: "chtc-jobs", Driver: "bridge", After: "guard"})
	var names []string
	for _, c := range r.Release.Components {
		names = append(names, c.Name)
	}
	eq(t, names, []string{"watch", "guard", "cache", "ep"})
	eq(t, r.Release.Components[2].DNS, []string{"192.0.2.1"})
	for _, mount := range r.Release.Components[0].Mounts {
		if mount.Target == "/host/dev" {
			t.Error("watch still has /host/dev")
		}
	}
}

func TestBadVariants(t *testing.T) {
	for text, want := range map[string]string{
		`{"base": "chtc-spark", "components": [{"name": "nope", "gpus": false}]}`:                                                  "components[nope]: none to change",
		`{"base": "chtc-spark", "components": [{"name": "ep", "gpu": false}]}`:                                                     `unknown field "gpu"`,
		`{"base": "chtc-wsl", "components": [{"name": "ep", "GPUs": false}]}`:                                                      "the field is gpus",
		`{"base": "chtc-wsl", "components": [{"name": "ep", "docker_jobs": {"GPUs": false}}]}`:                                     "the field is gpus",
		`{"base": "chtc-spark", "components": [{"name": "x", "$add": true, "image": "@IMAGE@", "Host": "a", "host": "b"}]}`:        "both Host and host",
		`{"base": "chtc-spark", "colour": "blue"}`:                                                                                 `unknown field "colour"`,
		`{"base": "chtc-spark", "components": [{"name": "ep", "$insert": true}]}`:                                                  "unknown $insert",
		`{"base": "chtc-spark", "components": [{"name": "ep", "$add": true}]}`:                                                     "there already",
		`{"base": "chtc-spark", "components": [{"name": "nope", "$remove": true}]}`:                                                "none to change",
		`{"base": "chtc-spark", "components": [{"name": "ep", "$remove": true, "gpus": false}]}`:                                   "$remove with other fields",
		`{"base": "chtc-spark", "components": [{"name": "ep", "$add": true, "$remove": true}]}`:                                    "more than one",
		`{"base": "chtc-spark", "components": [{"name": "ep", "$after": "nope"}]}`:                                                 "no nope",
		`{"base": "chtc-spark", "components": [{"name": "ep", "mounts": [{"target": "/nope"}]}]}`:                                  "mounts[/nope]: none to change",
		`{"base": "chtc-spark", "components": [{"name": "ep", "files": [{"template": "@x"}]}]}`:                                    "an entry has no path",
		`{"base": "chtc-spark", "components": [{"name": "ep", "seccomp": null}]}`:                                                  "nothing to remove",
		`{"base": "chtc-spark", "components": [{"gpus": false}]}`:                                                                  "an entry has no name",
		`{"base": "chtc-spark", "components": {"ep": {"gpus": false}}}`:                                                            "components: not a list",
		`{"base": "chtc-spark", "variables": {"NOPE": {"default": "1"}}}`:                                                          "variables[NOPE]: none to change",
		`{"base": "chtc-spark", "variables": {"CONDOR_HOST": {"$after": "x"}}}`:                                                    "bad $after",
		`{"base": "chtc-spark", "variables": {"CONDOR_HOST": {"defalt": "x"}}}`:                                                    `unknown field "defalt"`,
		`{"base": "chtc-spark", "host": "wsl", "$add": true}`:                                                                      "$add is only for an entry",
		`{"base": "chtc-spark", "components": [{"name": "y", "$add": true, "mounts": [{"$add": true}]}]}`:                          "$add is only for an entry",
		`{"base": "chtc-spark", "name": "y"}`:                                                                                      "may not set name",
		`{"base": "chtc-spark", "epoch": 4}`:                                                                                       "may not set epoch",
		`{"components": []}`:                                                                                                       "no base",
		`{"base": "nope"}`:                                                                                                         "no nope.json",
		`{"base": "../release"}`:                                                                                                   "bad name",
		`{"base": "x"}`:                                                                                                            "its own base",
		`{"base": "chtc-spark", "include": ["release.json"]}`:                                                                      "not a variant",
		`{"base": "chtc-spark", "include": "chtc-wsl"}`:                                                                            "include is not a list",
		`{"base": "chtc-spark", "components": [{"name": "ep", "files": [{"path": "a", "$add": true, "template": "@../x"}]}]}`:      "not a file's name",
		`{"base": "chtc-spark", "components": [{"name": "ep", "files": [{"path": "a", "$add": true, "template": "@none.conf"}]}]}`: "@none.conf: in none of",
		`{"base": "chtc-spark", "components": [{"name": "ep", "gpus": false}]}`:                                                    "gpus without the component's gpus",
		`{"base": "chtc-spark"} {}`:                                                                                                "more than one JSON value",

		`{"base": "chtc-spark", "minimum_version": "v1.2.3"}`:        "may not set minimum_version",
		`{"base": "chtc-spark", "zygote_minimum_version": "v1.2.3"}`: "may not set zygote_minimum_version",
	} {
		_, err := buildVariant(t, text, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}

func TestAVariantFindsItsOwnFirst(t *testing.T) {
	// A variant of the same name beside the file is taken before the
	// source's, and include applies the changes of a variant, not its base.
	dir := variantDir(t, map[string]string{
		"chtc-wsl.json": `{"base": "chtc-spark", "host": "wsl"}`,
		"a.json":        `{"base": "chtc-wsl", "include": ["b"]}`,
		"b.json":        `{"base": "chtc-spark", "components": [{"name": "ep", "pids_limit": 7}]}`,
	})
	r, err := Build(options(testImages[0], filepath.Join(dir, "a.json")))
	if err != nil {
		t.Fatal(err)
	}
	eq(t, r.Release.Host, "wsl")
	if _, ok := r.Release.Variables["HTC_EP_SHARE_GPU"]; ok {
		t.Error("the source's chtc-wsl was taken")
	}
	ep, err := need(r.Release, "ep")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, ep.PidsLimit, 7)
}

func TestTheImageIsRequiredOnlyWhereItIsNamed(t *testing.T) {
	var usage *UsageError
	if _, err := Build(options("", "chtc-spark")); !errors.As(err, &usage) {
		t.Errorf("chtc-spark without an image: %v", err)
	}
	if _, err := Build(options(testImages[0], "chtc-mac")); err != nil {
		t.Errorf("chtc-mac with an image: %v", err)
	}
}

// need is the component of r named name.
func need(r *release.Release, name string) (*release.Component, error) {
	for i := range r.Components {
		if r.Components[i].Name == name {
			return &r.Components[i], nil
		}
	}
	return nil, fmt.Errorf("no component %s", name)
}
