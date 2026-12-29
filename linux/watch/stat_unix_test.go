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

//go:build unix

package watch

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTerminals(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for path, when := range map[string]int64{a: 1000, b: 1900} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Unix(when, 0), time.Unix(when, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if got, ok := terminalIdle(2000, []string{a, b, filepath.Join(dir, "nonexistent")}); !ok || got != 100 {
		t.Errorf("%d, %v", got, ok)
	}
	if _, ok := terminalIdle(2000, nil); ok {
		t.Error("idle without terminals")
	}
}
