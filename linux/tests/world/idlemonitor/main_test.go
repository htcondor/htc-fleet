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
	"path/filepath"
	"testing"
)

func TestGetIdletime(t *testing.T) {
	file := filepath.Join(t.TempDir(), "idle")
	if err := os.WriteFile(file, []byte("5000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := (Monitor{File: file}).GetIdletime(); err != nil || n != 5000000 {
		t.Errorf("%d %v", n, err)
	}
	if err := os.WriteFile(file, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Monitor{File: file}).GetIdletime(); err == nil {
		t.Error("x is read")
	}
}
