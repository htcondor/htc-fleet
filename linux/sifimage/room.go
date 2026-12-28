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

package sifimage

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// ErrNoRoom is the error of Room when the disk is too full.
var ErrNoRoom = errors.New("there is not enough disk space to convert the .sif image")

// Room is an Options.Room that wants twice the layer's size, and a GiB, free
// on the file system of dir: "docker load" keeps the archive while it unpacks
// the layer. Docker's own disk is not seen from here; on these machines it is
// the one that holds dir.
func Room(dir string) func(int64) error {
	return func(layer int64) error {
		var st unix.Statfs_t
		if err := unix.Statfs(dir, &st); err != nil {
			return nil //nolint:nilerr // a disk that cannot be asked is not taken to be full
		}
		free := int64(st.Bavail) * int64(st.Bsize) //nolint:gosec,unconvert // sizes of a file system; Bsize is int64 on Linux only
		if need := 2*layer + 1<<30; free < need {
			return fmt.Errorf("%w: it needs %d MiB, and %d MiB are free", ErrNoRoom, need>>20, free>>20)
		}
		return nil
	}
}
