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
	"os"
	"syscall"
)

// fallocate(2)'s modes.
const (
	fallocKeepSize  = 0x01
	fallocPunchHole = 0x02
)

// Punch gives up a range of a file's bytes, which then read as zeros; the
// file keeps its size. It is an Options.Punch for the .sif file, which must
// be open for writing.
func Punch(f *os.File) func(offset, length int64) error {
	return func(offset, length int64) error {
		return syscall.Fallocate(int(f.Fd()), fallocPunchHole|fallocKeepSize, offset, length) //nolint:gosec // a file descriptor
	}
}
