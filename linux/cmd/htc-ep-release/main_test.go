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
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var image = "ghcr.io/x/htc-ep@sha256:" + strings.Repeat("a", 64)

func TestRender(t *testing.T) {
	out := filepath.Join(t.TempDir(), "r")
	var stderr bytes.Buffer
	// Flags may follow OUTDIR.
	if code := run([]string{"render", "--version", "1.2", out, "--image=" + image, "--epoch", "3", "--vpn"}, nil, &stderr); code != 0 {
		t.Fatalf("%d: %s", code, stderr.String())
	}
	if want := "chtc-spark-vpn 1.2, epoch 3: " + out + "\n"; stderr.String() != want {
		t.Errorf("%q", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(out, "ep.vpn.conf")); err != nil {
		t.Error(err)
	}
	// It does not write over a release.
	if code := run([]string{"render", "--image", image, "--version", "1.2", "--epoch", "3", out}, nil, &stderr); code != 1 {
		t.Errorf("%d", code)
	}
}

func TestRenderEachVariantOfADirectory(t *testing.T) {
	out := filepath.Join(t.TempDir(), "r")
	var stderr bytes.Buffer
	dir := filepath.Join("..", "..", "release", "variants")
	if code := run([]string{"render", "--variant", dir, "--image", image, "--version", "1.2", "--epoch", "3", out}, nil, &stderr); code != 0 {
		t.Fatalf("%d: %s", code, stderr.String())
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatal(paths, err)
	}
	for _, p := range paths {
		name := strings.TrimSuffix(filepath.Base(p), ".json")
		if !strings.Contains(stderr.String(), name+" 1.2, epoch 3: "+filepath.Join(out, name)+"\n") {
			t.Errorf("%s: %s", name, stderr.String())
		}
		if _, err := os.Stat(filepath.Join(out, name, "release.json")); err != nil {
			t.Error(err)
		}
	}
}

func TestANameIsAVariantBesideADirectoryOfThatName(t *testing.T) {
	source, err := filepath.Abs(filepath.Join("..", "..", "release"))
	if err != nil {
		t.Fatal(err)
	}
	files := filepath.Join(filepath.Dir(source), "files")
	t.Chdir(t.TempDir())
	if err := os.Mkdir("chtc-wsl", 0o700); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	args := []string{"render", "--variant", "chtc-wsl", "--source", source, "--files", files, "--image", image, "--version", "1", "--epoch", "1", "out"}
	if code := run(args, nil, &stderr); code != 0 {
		t.Fatalf("%d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join("out", "release.json")); err != nil {
		t.Error(err)
	}
}

func TestBadArguments(t *testing.T) {
	out := filepath.Join(t.TempDir(), "x")
	for _, args := range [][]string{
		{"--image", "ghcr.io/x/y:1", "--version", "1", "--epoch", "1"},
		{"--image", image + " ", "--version", "1", "--epoch", "1"},
		{"--image", image, "--version", `a"b`, "--epoch", "1"},
		{"--image", image, "--version", "1", "--epoch", "-1"},
		{"--image", image, "--version", "1", "--epoch", "x"},
		{"--image", image, "--version", "1"},
		{"--version", "1", "--epoch", "1"},
		{"--mac", "--image", image, "--version", "1", "--epoch", "1"},
		{"--mac", "--vpn", "--version", "1", "--epoch", "1"},
		{"--mac", "--wsl", "--version", "1", "--epoch", "1"},
		{"--variant", "chtc-wsl", "--vpn", "--image", image, "--version", "1", "--epoch", "1"},
		{"--variant", "chtc-spark", "--version", "1", "--epoch", "1"},
		{"--variant", "a b", "--image", image, "--version", "1", "--epoch", "1"},
	} {
		var stderr bytes.Buffer
		if code := run(append(append([]string{"render"}, args...), out), nil, &stderr); code != 2 {
			t.Errorf("%v: %d %s", args, code, stderr.String())
		}
		if _, err := os.Stat(out); err == nil {
			t.Fatalf("%v: %s was made", args, out)
		}
	}
}

func TestDiff(t *testing.T) {
	out := filepath.Join(t.TempDir(), "mac")
	if code := run([]string{"render", "--mac", "--version", "1", "--epoch", "1", out}, nil, &bytes.Buffer{}); code != 0 {
		t.Fatal(code)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"diff", "none", out}, &stdout, &stderr); code != 0 {
		t.Fatalf("%d: %s", code, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "## chtc-mac 1, epoch 1\n\n| | Was | Will be |\n|---|---|---|\n| Image | none | none |\n") {
		t.Errorf("%s", stdout.String())
	}
	if code := run([]string{"diff", out}, &stdout, &stderr); code != 1 {
		t.Errorf("%d", code)
	}
}
