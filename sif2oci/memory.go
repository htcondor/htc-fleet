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
	"io"

	"github.com/htcondor/htc-fleet/sif2oci/sif"
	"github.com/htcondor/htc-fleet/sif2oci/squashfs"
)

// What a conversion needs of memory: the metadata and fragment blocks it
// keeps, and what it keeps of each inode while it lists the file system,
// some 500 bytes, with room for the garbage collector.
const (
	memoryBase     = 256 << 20
	memoryPerInode = 1 << 10

	// MaxInodes is the most inodes an image converted here may have.
	MaxInodes = maxEntries
	// MaxMemory is the most memory a conversion is given.
	MaxMemory = memoryBase + MaxInodes*memoryPerInode
)

// Info is what an image's superblock says of it.
type Info = squashfs.Info

// Inspect reads what an image's partition and superblock say, without
// listing its file system: an image whose compression is not read here, or
// that is encrypted, is an error.
func Inspect(r io.ReaderAt, size int64) (Info, error) {
	part, err := sif.FindPartition(r, size)
	if err != nil {
		return Info{}, err
	}
	return squashfs.Stat(io.NewSectionReader(r, part.Offset, part.Size), part.Size)
}

// Memory is the memory to convert an image of so many inodes in, or an
// error if it has more than MaxInodes.
func Memory(inodes uint32) (int64, error) {
	if inodes > MaxInodes {
		return 0, fmt.Errorf("the image has %d files and directories; at most %d are converted here", inodes, MaxInodes)
	}
	return memoryBase + int64(inodes)*memoryPerInode, nil
}
