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

package main

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/sif2oci/internal/siftest"
)

// TestOutputThatIsNotAFile: -o naming a FIFO, or anything else that is not
// a regular file, writes to it directly, and leaves no other file.
func TestOutputThatIsNotAFile(t *testing.T) {
	img := image(t, "apptainer.sqfs", siftest.Squash)
	dir := t.TempDir()
	fifo := filepath.Join(dir, "archive")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	read := make(chan []byte)
	go func() {
		f, err := os.Open(fifo) //nolint:gosec // the test's own FIFO
		if err != nil {
			read <- nil
			return
		}
		defer func() { _ = f.Close() }()
		b, _ := io.ReadAll(f)
		read <- b
	}()
	if code, out, errs := call("-o", fifo, img); code != 0 || out != "" || errs != "" {
		t.Fatalf("%d, %d bytes, %q", code, len(out), errs)
	}
	select {
	case archive := <-read:
		checkArchive(t, archive, nil)
	case <-time.After(30 * time.Second):
		t.Fatal("nothing was written to the FIFO")
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Type()&os.ModeNamedPipe == 0 {
		t.Errorf("left %v", left)
	}
}
