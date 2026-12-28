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

package ownerprobe

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFreeMB(t *testing.T) {
	dir := t.TempDir()
	got, err := freeMB(dir)
	if err != nil {
		t.Fatal(err)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}
	if want := int64(st.Bavail) * st.Frsize >> 20; got < want-64 || got > want+64 { //nolint:gosec // a test
		t.Errorf("%d MB free, want about %d", got, want)
	}
	if _, err := freeMB(filepath.Join(dir, "missing")); err == nil {
		t.Error("free space where there is no file system")
	}
}
