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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestALogThatHasGrownMovesAside(t *testing.T) {
	path := filepath.Join(t.TempDir(), "PolicyLog")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 99)+"\n"), 0o640); err != nil { //nolint:gosec // a log's mode, which the new one keeps
		t.Fatal(err)
	}
	logTo(path, "first", 200)
	if text, _ := Read(path); !strings.HasSuffix(text, " first\n") || len(text) < 100 {
		t.Errorf("before the limit: %q", text)
	}
	logTo(path, "second", 100)
	old, _ := Read(path + ".old")
	text, _ := Read(path)
	if !strings.HasSuffix(old, " first\n") || !strings.HasSuffix(text, " second\n") || strings.Contains(text, "first") {
		t.Errorf("old %q, new %q", old, text)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("new log: %v, %v", fi, err)
	}
	logTo(path, "third", 100)
	if old, _ := Read(path + ".old"); !strings.HasSuffix(old, " first\n") {
		t.Errorf("moved a log under the limit: %q", old)
	}
}

func TestTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(path, []byte("a\nbc\nd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for most, want := range map[int64]string{3: "\nd\n", 100: "a\nbc\nd\n", 0: ""} {
		if got := Tail(path, most); got != want {
			t.Errorf("%d: %q, want %q", most, got, want)
		}
	}
	if got := Tail(path+".missing", 10); got != "" {
		t.Errorf("missing: %q", got)
	}
}

func TestALogIsMovedOnceWhenTwoWritersFindItFull(t *testing.T) {
	path := filepath.Join(t.TempDir(), "PolicyLog")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 99)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Both writers have the full log open; the first moves it.
	first, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // the test's log
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // the test's log
	if err != nil {
		t.Fatal(err)
	}
	fi, err := first.Stat()
	if err != nil {
		t.Fatal(err)
	}
	g := rotate(path, first, fi)
	_, _ = g.WriteString("one\n")
	_ = g.Close()
	g = rotate(path, second, fi)
	_, _ = g.WriteString("two\n")
	_ = g.Close()
	old, _ := Read(path + ".old")
	text, _ := Read(path)
	if old != strings.Repeat("x", 99)+"\n" || text != "one\ntwo\n" {
		t.Errorf("old %q, new %q", old, text)
	}
}
