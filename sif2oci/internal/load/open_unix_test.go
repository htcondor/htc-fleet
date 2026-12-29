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

//go:build linux || darwin

package load

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSymlink(t *testing.T) {
	d, path, _ := setup(t)
	link := filepath.Join(t.TempDir(), "link.sif")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := File(context.Background(), link, options(d, t)); err == nil {
		t.Error("File loaded the file that a symbolic link names")
	}
	if d.Count(t, "load") != 0 {
		t.Errorf("calls %q", d.Calls(t))
	}
}

func TestFIFO(t *testing.T) {
	d, _, _ := setup(t)
	fifo := filepath.Join(t.TempDir(), "img.sif")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	if _, err := File(context.Background(), fifo, options(d, t)); err == nil {
		t.Error("File loaded a FIFO")
	}
}

func TestSameOwner(t *testing.T) {
	d, path, want := setup(t)
	o := options(d, t)
	o.SameOwner = true
	if image, err := File(context.Background(), path, o); err != nil || image != want {
		t.Fatalf("File of the directory owner's file: %q, %v", image, err)
	}

	// A file of this user's in a directory of another's.
	var st syscall.Stat_t
	dir := "/tmp"
	if err := syscall.Stat(dir, &st); err != nil || int(st.Uid) == os.Getuid() {
		t.Skip("no directory of another user's to try")
	}
	data, err := os.ReadFile(path) //nolint:gosec // a test's file
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(dir, "sif2oci-test-*.sif")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = os.Remove(f.Name()) })
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	d2, _, _ := setup(t)
	if _, err := File(context.Background(), f.Name(), options(d2, t)); err != nil {
		t.Fatalf("File without SameOwner: %v", err)
	}
	o2 := options(d2, t)
	o2.SameOwner = true
	o2.Prefix = "example.invalid/other"
	if _, err := File(context.Background(), f.Name(), o2); err == nil {
		t.Error("File loaded a file that is not its directory owner's")
	}
}
