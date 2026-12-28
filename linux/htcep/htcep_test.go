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

package htcep

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("a\nb\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := Read(path); got != "a\nb\n" || !ok {
		t.Errorf("%q, %v", got, ok)
	}
	if _, ok := Read(path + ".missing"); ok {
		t.Error("read a file that is not there")
	}
}

func TestSplitLines(t *testing.T) {
	for s, want := range map[string][]string{
		"":       nil,
		"a":      {"a"},
		"a\n":    {"a"},
		"\n":     {""},
		"a\r\nb": {"a", "b"},
		"a\n\nb": {"a", "", "b"},
	} {
		if got := SplitLines(s); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %q, want %q", s, got, want)
		}
	}
}

func TestParseNumbers(t *testing.T) {
	if n, ok := ParseInt(" 900\n"); !ok || n != 900 {
		t.Error(n, ok)
	}
	if _, ok := ParseInt("1.5"); ok {
		t.Error("1.5 is whole")
	}
	if f, ok := ParseFloat(" 1e999 "); !ok || !math.IsInf(f, 1) {
		t.Error(f, ok)
	}
	if _, ok := ParseFloat("soon"); ok {
		t.Error("soon is a number")
	}
}

func TestFormatFloat(t *testing.T) {
	for f, want := range map[float64]string{0: "0.0", 1: "1.0", 0.25: "0.25", 1e16: "1e+16", 1e-4: "0.0001",
		1.5e-5: "1.5e-05", -2.5: "-2.5", math.Inf(1): "inf"} {
		if got := FormatFloat(f); got != want {
			t.Errorf("%v: %q, want %q", f, got, want)
		}
	}
}

func TestImagesHaveDifferentNamesHere(t *testing.T) {
	digest := strings.Repeat("b", 64)
	for image, want := range map[string]string{
		"ubuntu":                            "ubuntu:latest",
		"nas/b":                             "nas/b:latest",
		"ghcr.io/a/b:1":                     "ghcr.io/a/b:1",
		"example.org:5000/a/b:1":            "registry_6578616d706c652e6f72673a35303030.hex/a/b:1",
		"Example.org/a/b:1":                 "registry_4578616d706c652e6f7267.hex/a/b:1",
		"a/b@sha256:" + digest:              "by_digest.sha256/a/b:sha256-" + digest,
		"a/b:1@sha256:" + digest:            "by_digest.sha256/a/b:sha256-" + digest,
		"a/b:sha256-" + digest:              "a/b:sha256-" + digest,
		"localhost:5000/a@sha256:" + digest: "by_digest.sha256/registry_6c6f63616c686f73743a35303030.hex/a:sha256-" + digest,
	} {
		if got, err := LocalName(image); err != nil || got != want {
			t.Errorf("%s: %q, %v", image, got, err)
		}
	}
}

func TestTheImageComesBackFromItsName(t *testing.T) {
	digest := strings.Repeat("c", 64)
	for _, image := range []string{"ubuntu:latest", "nas/b:1", "ghcr.io/a/b:1", "example.org:5000/a/b:1", "Example.org/a/b:1",
		"LOCALHOST:5000/x:Y", "a/b@sha256:" + digest, "Reg.example:443/a@sha256:" + digest, "localhost/a:1"} {
		local, err := LocalName(image)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := ImageOf(local); !ok || got != image {
			t.Errorf("%s: %s gives %q, %v", image, local, got, ok)
		}
	}
	if got, ok := ImageOf(mustLocal(t, "a:1@sha256:"+digest)); !ok || got != "a@sha256:"+digest {
		t.Errorf("a tag and a digest: %q, %v", got, ok)
	}
	for _, local := range []string{"ubuntu", "by_digest.sha256/a:1", "registry_6.hex/a:1", "registry_2e.hex/a:1",
		"registry_6c6f63616c686f7374.hex/a:1", "by_digest.sha256/a:sha256-12", "a/B:1", "x_y.z/a:1"} {
		if got, ok := ImageOf(local); ok {
			t.Errorf("%s gives %q", local, got)
		}
	}
}

func mustLocal(t *testing.T, image string) string {
	t.Helper()
	local, err := LocalName(image)
	if err != nil {
		t.Fatal(err)
	}
	return local
}

func TestNamesThatDockerReadsAsARegistryAreRegistries(t *testing.T) {
	for _, image := range []string{"by_digest.sha256/a:1", "registry_41.hex/a:1", "a_b.c/d", "x_y:5000/a"} {
		if _, ok := ParseImage(image); ok {
			t.Errorf("%s is the name of an image", image)
		}
	}
	for image, want := range map[string]ImageRef{
		"nas/b":           {Path: "nas/b", Tag: ""},
		"NAS/b":           {Host: "NAS", Path: "b"},
		"localhost/b:1":   {Host: "localhost", Path: "b", Tag: "1"},
		"a.b":             {Path: "a.b"},
		"my-org/x":        {Path: "my-org/x"},
		"h.example:5/x/y": {Host: "h.example:5", Path: "x/y"},
	} {
		if got, ok := ParseImage(image); !ok || got != want {
			t.Errorf("%s: %+v, %v", image, got, ok)
		}
	}
}
