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

package siftest

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Image writes a .sif image of one of the test file systems in
// squashfs/testdata, such as "gzip.sqfs", to a file of this name in dir,
// and is its path.
func Image(t *testing.T, dir, file, fsys string) string {
	t.Helper()
	_, self, _, _ := runtime.Caller(0)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(self), "..", "..", "squashfs", "testdata", fsys)) //nolint:gosec // the tests' own files
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, file)
	if err := os.WriteFile(path, Wrap(data, Squash, "02"), 0o600); err != nil { //nolint:gosec // a test's directory
		t.Fatal(err)
	}
	return path
}
