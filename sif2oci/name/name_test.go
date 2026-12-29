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

package name

import (
	"strings"
	"testing"
)

const hex64 = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

func TestCheck(t *testing.T) {
	good := []string{
		Default,
		"localhost/sif",
		"localhost:5000/sif",
		"registry.example.org:5000/a/b-c/d_e/f.g/h__i",
		"x.invalid/s",
		"x.invalid/" + strings.Repeat("a", MaxPrefix-len("x.invalid/")),
	}
	for _, p := range good {
		if err := Check(p); err != nil {
			t.Errorf("Check(%q): %v", p, err)
		}
	}
	bad := []string{
		"",
		"sif",                           // no registry host
		"library/sif",                   // Docker Hub
		"localhost",                     // no repository
		"x.invalid",                     // no repository
		"x.invalid/",                    // empty component
		"x.invalid//sif",                // empty component
		"X.invalid/sif",                 // upper case
		"x.invalid/Sif",                 // upper case
		"x.invalid/sif:tag",             // a tag
		"x.invalid/sif@sha256:" + hex64, // a digest
		"x.invalid/-sif",                // starts with a separator
		"x.invalid/sif-",                // ends with a separator
		"x.invalid/a___b",               // three underscores
		"x.invalid/a..b",                // two dots
		"-x.invalid/sif",                // host starts with a hyphen
		"x.invalid:port/sif",            // a port that is not a number
		"x.invalid/s i f",               // a space
		"x.invalid/sif\n",               // a newline
		"x.invalid/" + strings.Repeat("a", MaxPrefix-len("x.invalid/")+1),
	}
	for _, p := range bad {
		if err := Check(p); err == nil {
			t.Errorf("Check(%q) passed", p)
		}
	}
}

func TestOfAndParse(t *testing.T) {
	n := Of(Default, hex64)
	if want := "sif2oci.invalid/sif:sha256-" + hex64; n != want {
		t.Fatalf("Of = %q, want %q", n, want)
	}
	if s, ok := Parse(Default, n); !ok || s != hex64 {
		t.Errorf("Parse(%q) = %q, %v", n, s, ok)
	}
	if len(Of(strings.Repeat("a", MaxPrefix), hex64)) > 255 {
		t.Error("a name is longer than Docker's 255 characters")
	}
	for _, image := range []string{
		"",
		Default,
		Default + ":latest",
		Default + ":sha256-" + hex64[1:],
		Default + ":sha256-" + hex64 + "0",
		Default + ":sha256-" + strings.ToUpper(hex64),
		Default + ":md5-" + hex64[:32],
		"other.invalid/sif:sha256-" + hex64,
		Default + "x:sha256-" + hex64,
		"docker://" + n,
	} {
		if s, ok := Parse(Default, image); ok {
			t.Errorf("Parse(%q) = %q", image, s)
		}
	}
}

func TestUnder(t *testing.T) {
	for image, want := range map[string]bool{
		Default:                        true,
		Default + ":latest":            true,
		Default + "@sha256:" + hex64:   true,
		"SIF2OCI.invalid/SIF:sha256-x": true,
		Default + "x:latest":           false,
		Default + "/more:latest":       false,
		"sif2oci.invalid/si":           false,
		"ubuntu:24.04":                 false,
	} {
		if got := Under(Default, image); got != want {
			t.Errorf("Under(%q) = %v", image, got)
		}
	}
}

func TestSum(t *testing.T) {
	s, err := Sum(strings.NewReader("test"))
	if err != nil || s != hex64 {
		t.Errorf("Sum = %q, %v", s, err)
	}
}
