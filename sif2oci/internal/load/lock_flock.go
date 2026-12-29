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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// lock waits for the lock of the image of a .sif file of this SHA-256, and
// is what lets it go. The lock file is made readable by everyone, so that
// every user's loads share it; one that cannot be had is said on stderr,
// and the load goes on without it.
func lock(dir, sum string, stderr io.Writer) func() {
	path := filepath.Join(dir, "sif2oci-"+sum+".lock")
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE|syscall.O_NOFOLLOW, 0o644) //nolint:gosec // a name made here, in the directory its user names
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "sif2oci: not locked: %v\n", err)
		return func() {}
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX) //nolint:gosec // a file descriptor
		if err != syscall.EINTR {                         //nolint:errorlint // a system call's own error
			break
		}
	}
	if err != nil {
		_ = f.Close()
		_, _ = fmt.Fprintf(stderr, "sif2oci: not locked: %s: %v\n", path, err)
		return func() {}
	}
	return func() { _ = f.Close() }
}
