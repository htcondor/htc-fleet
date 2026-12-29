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
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/sif2oci/internal/fakedocker"
	"github.com/htcondor/htc-fleet/sif2oci/internal/siftest"
	"github.com/htcondor/htc-fleet/sif2oci/name"
)

func TestLoad(t *testing.T) {
	d := fakedocker.New(t)
	img := siftest.Image(t, t.TempDir(), "img.sif", "gzip.sqfs")
	lockDir := t.TempDir()
	code, stdout, stderr := call("load", "--docker", d.Path, "--lock-dir", lockDir, "-t", "me/img:1", img)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	image := strings.TrimSuffix(stdout, "\n")
	if _, ok := name.Parse(name.Default, image); !ok || strings.Contains(image, "\n") {
		t.Fatalf("printed %q", stdout)
	}
	if !d.Has(image) || !d.Has("me/img:1") || d.Count(t, "load") != 1 {
		t.Errorf("calls %q", d.Calls(t))
	}
	// Again, from $DOCKER: nothing more is loaded.
	t.Setenv("DOCKER", d.Path)
	if code, again, stderr := call("load", "--lock-dir", lockDir, img); code != 0 || again != stdout {
		t.Errorf("exit %d, printed %q: %s", code, again, stderr)
	}
	if d.Count(t, "load") != 1 {
		t.Errorf("calls %q", d.Calls(t))
	}
	if code, _, _ := call("load", "--docker", d.Path, "--lock-dir", lockDir, "--expect", image, img); code != 0 {
		t.Errorf("--expect its own name: exit %d", code)
	}
	if code, _, _ := call("load", "--docker", d.Path, "--lock-dir", lockDir, "--expect", "ubuntu:24.04", img); code != 1 {
		t.Errorf("--expect ubuntu:24.04: exit %d", code)
	}
}

func TestLoadUsage(t *testing.T) {
	for _, args := range [][]string{
		{"load"},
		{"load", "a.sif", "b.sif"},
		{"load", "--prefix", "NotOne", "a.sif"},
		{"load", "--prefix", "sif", "a.sif"},
		{"load", "--punch", "a.sif"},
		{"load", "-t", "", "a.sif"},
	} {
		if code, _, _ := call(args...); code != 2 {
			t.Errorf("%q: exit %d", args, code)
		}
	}
	if code, _, stderr := call("load", "--help"); code != 0 || !strings.Contains(stderr, "--prefix PREFIX") {
		t.Errorf("--help: exit %d: %s", code, stderr)
	}
	code, _, stderr := call("load", "--docker", fakedocker.New(t).Path, "--lock-dir", t.TempDir(), "absent.sif")
	if code != 1 || !strings.Contains(stderr, "absent.sif") {
		t.Errorf("absent.sif: exit %d: %s", code, stderr)
	}
}
