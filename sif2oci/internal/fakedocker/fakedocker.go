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

// Package fakedocker is a docker command for tests, a shell script. Its
// images are empty files, named after the images, in a directory of their
// own; "docker load" adds those that its archive's manifest names. It
// writes each command line it is given to a file. "docker create", "run"
// and "pull" do nothing.
package fakedocker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const script = `#!/bin/sh
dir='DIR'
echo "$*" >> "$dir/calls"
key() { printf '%s' "$1" | tr '/:@' '___'; }
failing() { [ -e "$dir/fail-$1" ]; }
case "$1" in
image)
	if failing inspect; then echo "Cannot connect to the Docker daemon" >&2; exit 1; fi
	if [ -e "$dir/images/$(key "$5")" ]; then echo sha256:0; exit 0; fi
	echo "Error response from daemon: No such image: $5" >&2
	exit 1 ;;
tag)
	if [ ! -e "$dir/images/$(key "$2")" ]; then echo "No such image: $2" >&2; exit 1; fi
	: > "$dir/images/$(key "$3")" ;;
load)
	cat > "$dir/archive.$$"
	if [ -e "$dir/slow-load" ]; then sleep 1; fi
	if failing load; then echo "load failed" >&2; exit 1; fi
	tar -xOf "$dir/archive.$$" manifest.json | sed 's/.*"RepoTags":\[\([^]]*\)\].*/\1/' | tr ',' '\n' | tr -d '"' |
		while read -r t || [ -n "$t" ]; do : > "$dir/images/$(key "$t")"; done
	mv "$dir/archive.$$" "$dir/archive"
	echo "Loaded image" ;;
rmi)
	shift
	for t; do rm -f "$dir/images/$(key "$t")"; done ;;
info)
	exit 1 ;;
create | run | pull)
	echo "$1 done" ;;
*)
	echo "fake docker: $1 is not known here" >&2
	exit 1 ;;
esac
`

// Docker is a fake docker command and its directory.
type Docker struct {
	Path, Dir string
}

// New writes a fake docker command in a new directory.
func New(t *testing.T) Docker {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "images"), 0o750); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte(strings.Replace(script, "DIR", dir, 1)), 0o700); err != nil { //nolint:gosec // a script for tests
		t.Fatal(err)
	}
	return Docker{Path: path, Dir: dir}
}

func key(image string) string {
	return strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(image)
}

// Add gives the fake an image.
func (d Docker) Add(t *testing.T, image string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d.Dir, "images", key(image)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Has is whether the fake has an image.
func (d Docker) Has(image string) bool {
	_, err := os.Stat(filepath.Join(d.Dir, "images", key(image)))
	return err == nil
}

// Set makes a command fail ("fail-inspect", "fail-load") or "docker load"
// take a second ("slow-load").
func (d Docker) Set(t *testing.T, what string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d.Dir, what), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Calls are the command lines the fake was given.
func (d Docker) Calls(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(d.Dir, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// Count is how many command lines started with the command.
func (d Docker) Count(t *testing.T, command string) int {
	t.Helper()
	n := 0
	for _, c := range d.Calls(t) {
		if c == command || strings.HasPrefix(c, command+" ") {
			n++
		}
	}
	return n
}
