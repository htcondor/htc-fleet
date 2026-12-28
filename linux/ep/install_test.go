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

package ep

import (
	"os"
	"path/filepath"
	"testing"
)

// TestInstallReplacesLink: a link at the destination is replaced, and what
// it points to is left alone.
func TestInstallReplacesLink(t *testing.T) {
	dir := t.TempDir()
	from, target, to := filepath.Join(dir, "from"), filepath.Join(dir, "target"), filepath.Join(dir, "to")
	if err := os.WriteFile(from, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, to); err != nil {
		t.Fatal(err)
	}
	if !install(from, to, os.Getuid(), os.Getgid(), 0o640) {
		t.Fatal("install failed")
	}
	if b, _ := os.ReadFile(target); string(b) != "keep\n" { //nolint:gosec // the test's own file
		t.Errorf("the link's target became %q", b)
	}
	fi, err := os.Lstat(to)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o640 {
		t.Errorf("the destination is %v", fi.Mode())
	}
	if b, _ := os.ReadFile(to); string(b) != "new\n" { //nolint:gosec // the test's own file
		t.Errorf("the destination has %q", b)
	}
}
