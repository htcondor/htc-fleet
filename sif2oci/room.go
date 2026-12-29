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

package sif2oci

import (
	"errors"
	"fmt"
)

// ErrNoRoom is the error of Room when the disk is too full.
var ErrNoRoom = errors.New("the disk is too full to convert the .sif image")

// Need is the free space that converting a layer of this size needs: twice
// the layer, and a GiB, as "docker load" keeps the archive while it unpacks
// the layer.
func Need(layer int64) int64 { return 2*layer + 1<<30 }

// Room is an Options.Room that wants Need(layer) free on the file system of
// dir, for when Docker keeps its images on that file system. A disk that
// cannot be asked is not taken to be full.
func Room(dir string) func(int64) error {
	return func(layer int64) error {
		free, ok := Free(dir)
		if need := Need(layer); ok && free < need {
			return fmt.Errorf("%w: it needs %d MiB, and %d MiB are free", ErrNoRoom, need>>20, free>>20)
		}
		return nil
	}
}
