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
	"os"
	"path/filepath"
	"syscall"
)

// open opens the file at path, which may not be a symbolic link. If
// sameOwner, the file must belong to the owner of its directory.
func open(path string, sameOwner bool) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // the file its user names
	if err != nil {
		return nil, err
	}
	if !sameOwner {
		return f, nil
	}
	fail := func(err error) (*os.File, error) {
		_ = f.Close()
		return nil, err
	}
	var file, dir syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &file); err != nil { //nolint:gosec // a file descriptor
		return fail(err)
	}
	if err := syscall.Lstat(filepath.Dir(path), &dir); err != nil {
		return fail(err)
	}
	if file.Uid != dir.Uid {
		return fail(fmt.Errorf("%s belongs to user %d, not to %d, the owner of its directory", path, file.Uid, dir.Uid))
	}
	return f, nil
}
