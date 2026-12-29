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

package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestDockerfileLinks checks that the image links every program, and only
// those, to htc-ep.
func TestDockerfileLinks(t *testing.T) {
	b, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)for p in (.*?); do`).FindSubmatch(b)
	if m == nil {
		t.Fatal("no list of programs in the Dockerfile")
	}
	linked := strings.Fields(strings.ReplaceAll(string(m[1]), `\`, " "))
	var names []string
	for n := range programs {
		names = append(names, n)
	}
	slices.Sort(names)
	slices.Sort(linked)
	if !slices.Equal(linked, names) {
		t.Errorf("the Dockerfile links %v; htc-ep has %v", linked, names)
	}
}

func TestProgramName(t *testing.T) {
	for _, c := range []struct{ argv0, comm, want string }{
		{"/usr/local/lib/htc-ep/guard", "guard", "guard"},
		{"OWNER", "owner-probe", "owner-probe"},
		{"/usr/local/bin/htc-ep", "htc-ep", "htc-ep"},
		{"htc-ep", "something", "htc-ep"},
		{"elsewhere", "elsewhere", "elsewhere"},
		{"pelican_plugin", "pelican_plugin", "pelican_plugin"},
	} {
		if got := programName(c.argv0, c.comm); got != c.want {
			t.Errorf("programName(%q, %q) = %q, want %q", c.argv0, c.comm, got, c.want)
		}
	}
}

// TestNamesFitComm: the kernel keeps 15 bytes of a process's name.
func TestNamesFitComm(t *testing.T) {
	for n := range programs {
		if len(n) > 15 {
			t.Errorf("%s is longer than a process's name may be", n)
		}
	}
}
