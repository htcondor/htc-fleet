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
	"fmt"
	"os"
)

// Unchanged is an error if f changed since before was taken of it, or does
// not have size bytes: on Linux its change time and inode say so, elsewhere
// its modification time. A file that something may write while it is
// converted is checked before and after.
func Unchanged(f *os.File, before os.FileInfo, size int64) error {
	now, err := f.Stat()
	if err != nil {
		return err
	}
	if changed(before, now) || now.Size() != size {
		return fmt.Errorf("%s changed while it was read", f.Name())
	}
	return nil
}
