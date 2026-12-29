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

package siftest

import (
	"bytes"
	"encoding/binary"
)

// Inode is an inode of a file system that Build writes: a directory, or a
// file whose blocks are none of them stored.
type Inode struct {
	Dir     bool
	Entries []Entry // a directory's listing, in the order given
	// Window makes a directory's listing a part of another directory's.
	Window *Window
	Nlink  uint32 // a file's links; 0 is 1
	Blocks int    // a file's blocks of BlockSize bytes, each of zeros
}

// Entry is a name in a directory, for the inode of that index.
type Entry struct {
	Name  string
	Inode int
}

// Window is a listing that is entries From to before To of the listing of
// inode Of. Every entry of a listing has a header of its own, so a window
// is a listing too.
type Window struct{ Of, From, To int }

// BlockSize is the block size of the file systems that Build writes.
const BlockSize = 4096

// Build writes a SquashFS 4.0 file system of these inodes, the first the
// root, with its metadata stored uncompressed. Its superblock says it has
// declared inodes, or as many as there are if declared is negative.
func Build(inodes []Inode, declared int) []byte {
	le := binary.LittleEndian
	u16 := func(b *bytes.Buffer, v uint16) { _ = binary.Write(b, le, v) }
	u32 := func(b *bytes.Buffer, v uint32) { _ = binary.Write(b, le, v) }
	u64 := func(b *bytes.Buffer, v uint64) { _ = binary.Write(b, le, v) }
	// Where each block of uncompressed metadata starts: a header of 2
	// bytes, then 8 KiB.
	ref := func(pos int) (uint32, uint16) { return uint32(pos / 8192 * 8194), uint16(pos % 8192) } //nolint:gosec // small test images

	at := make([]int, len(inodes))
	pos := 0
	for i, in := range inodes {
		at[i] = pos
		if in.Dir {
			pos += 16 + 24
		} else {
			pos += 16 + 40 + 4*in.Blocks
		}
	}

	var dirs bytes.Buffer
	starts := make([][]int, len(inodes)) // where each entry of a listing starts
	ends := make([]int, len(inodes))
	for i, in := range inodes {
		for _, e := range in.Entries {
			starts[i] = append(starts[i], dirs.Len())
			block, offset := ref(at[e.Inode])
			kind := uint16(2)
			if inodes[e.Inode].Dir {
				kind = 1
			}
			u32(&dirs, 0)
			u32(&dirs, block)
			u32(&dirs, uint32(e.Inode+1)) //nolint:gosec // small test images
			u16(&dirs, offset)
			u16(&dirs, 0)
			u16(&dirs, kind)
			u16(&dirs, uint16(len(e.Name)-1)) //nolint:gosec // short names
			dirs.WriteString(e.Name)
		}
		ends[i] = dirs.Len()
	}

	var table bytes.Buffer
	for i, in := range inodes {
		kind := uint16(9)
		if in.Dir {
			kind = 8
		}
		u16(&table, kind)
		u16(&table, 0o755)
		u16(&table, 0)
		u16(&table, 0)
		u32(&table, 0)
		u32(&table, uint32(i+1)) //nolint:gosec // small test images
		if !in.Dir {
			nlink := max(in.Nlink, 1)
			u64(&table, 0)
			u64(&table, uint64(in.Blocks)*BlockSize) //nolint:gosec // not negative
			u64(&table, 0)
			u32(&table, nlink)
			u32(&table, 0xffffffff)
			u32(&table, 0)
			u32(&table, 0xffffffff)
			for range in.Blocks {
				u32(&table, 0)
			}
			continue
		}
		start, end := 0, 0
		if len(in.Entries) > 0 {
			start, end = starts[i][0], ends[i]
		}
		if w := in.Window; w != nil {
			start, end = starts[w.Of][w.From], ends[w.Of]
			if w.To < len(starts[w.Of]) {
				end = starts[w.Of][w.To]
			}
		}
		block, offset := ref(start)
		size := uint32(end - start + 3) //nolint:gosec // small test images
		if end == start {
			block, offset, size = 0, 0, 3
		}
		u32(&table, 2)
		u32(&table, size)
		u32(&table, block)
		u32(&table, 0)
		u16(&table, 0)
		u16(&table, offset)
		u32(&table, 0xffffffff)
	}

	metadata := func(data []byte) []byte {
		var out bytes.Buffer
		for len(data) > 0 {
			n := min(8192, len(data))
			u16(&out, uint16(n)|0x8000) //nolint:gosec // at most 8192
			out.Write(data[:n])
			data = data[n:]
		}
		return out.Bytes()
	}
	var img bytes.Buffer
	img.Write(make([]byte, 96))
	inodeTable := img.Len()
	img.Write(metadata(table.Bytes()))
	dirTable := img.Len()
	img.Write(metadata(dirs.Bytes()))
	idBlock := img.Len()
	u16(&img, 0x8000|4)
	u32(&img, 0)
	idTable := img.Len()
	u64(&img, uint64(idBlock)) //nolint:gosec // not negative
	used := img.Len()
	for img.Len()%4096 != 0 {
		img.WriteByte(0)
	}
	b := img.Bytes()
	n := len(inodes)
	if declared >= 0 {
		n = declared
	}
	le.PutUint32(b[0:], 0x73717368)
	le.PutUint32(b[4:], uint32(n)) //nolint:gosec // small test images
	le.PutUint32(b[12:], BlockSize)
	le.PutUint16(b[20:], 1)  // gzip
	le.PutUint16(b[22:], 12) // log2 of the block size
	le.PutUint16(b[24:], 0x0010)
	le.PutUint16(b[26:], 1)
	le.PutUint16(b[28:], 4)
	le.PutUint64(b[40:], uint64(used))       //nolint:gosec // not negative
	le.PutUint64(b[48:], uint64(idTable))    //nolint:gosec // not negative
	le.PutUint64(b[56:], ^uint64(0))         // no extended attributes
	le.PutUint64(b[64:], uint64(inodeTable)) //nolint:gosec // not negative
	le.PutUint64(b[72:], uint64(dirTable))   //nolint:gosec // not negative
	le.PutUint64(b[80:], ^uint64(0))         // no fragments
	le.PutUint64(b[88:], ^uint64(0))         // no export table
	return b
}
