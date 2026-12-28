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

package squashfs

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
)

// Type is what an inode is.
type Type int

// The types of inode, each for both of the format's forms
const (
	Dir Type = iota + 1
	File
	Symlink
	BlockDev
	CharDev
	Fifo
	Socket
)

func (t Type) String() string {
	switch t {
	case Dir:
		return "directory"
	case File:
		return "file"
	case Symlink:
		return "symbolic link"
	case BlockDev:
		return "block device"
	case CharDev:
		return "character device"
	case Fifo:
		return "named pipe"
	case Socket:
		return "socket"
	}
	return "unknown"
}

// Inode is a file, directory or other entry, as the inode table has it.
type Inode struct {
	Ref    uint64 // where it is in the inode table
	Type   Type
	Mode   uint16 // permission bits, with setuid, setgid and sticky
	UID    uint32
	GID    uint32
	Mtime  uint32
	Number uint32
	Nlink  uint32

	Size     uint64  // a file's
	Blocks   []Block // a file's full blocks, and its last if it has no fragment
	Fragment *Block  // the fragment block that has the end of a file, if any
	FragOff  uint32  // where in it the end is
	Target   string  // a symbolic link's
	Device   uint32  // a device's number, as the kernel encodes it

	dirBlock  uint32 // where a directory's listing starts in the directory table
	dirOffset uint16
	dirSize   uint32
}

// Entry is a name in a directory.
type Entry struct {
	Name string
	Ref  uint64
	Type Type
}

// Root is the root directory.
func (fs *Reader) Root() (Inode, error) {
	in, err := fs.Inode(fs.sb.RootRef)
	if err == nil && in.Type != Dir {
		err = bad("the root is a %s", in.Type)
	}
	return in, err
}

// Inode reads the inode at a reference.
func (fs *Reader) Inode(ref uint64) (Inode, error) {
	if ref>>48 != 0 {
		return Inode{}, bad("inode reference %#x", ref)
	}
	c := &cursor{fs: fs, pos: fs.inodeTable + signed(ref>>16), offset: int(ref & 0xffff), end: fs.dirTable}
	read := c.read
	head, err := read(16)
	if err != nil {
		return Inode{}, err
	}
	le := binary.LittleEndian
	kind := le.Uint16(head)
	in := Inode{Ref: ref, Mode: le.Uint16(head[2:]) & 0o7777, Mtime: le.Uint32(head[8:]), Number: le.Uint32(head[12:])}
	uid, gid := int(le.Uint16(head[4:])), int(le.Uint16(head[6:]))
	if uid >= len(fs.ids) || gid >= len(fs.ids) {
		return Inode{}, bad("inode %d names user or group %d of %d", in.Number, max(uid, gid), len(fs.ids))
	}
	in.UID, in.GID = fs.ids[uid], fs.ids[gid]
	switch kind {
	case 1:
		b, err := read(16)
		if err != nil {
			return Inode{}, err
		}
		in.Type, in.dirBlock, in.Nlink = Dir, le.Uint32(b), le.Uint32(b[4:])
		in.dirSize, in.dirOffset = uint32(le.Uint16(b[8:])), le.Uint16(b[10:])
	case 8:
		b, err := read(24)
		if err != nil {
			return Inode{}, err
		}
		in.Type, in.Nlink, in.dirSize, in.dirBlock = Dir, le.Uint32(b), le.Uint32(b[4:]), le.Uint32(b[8:])
		in.dirOffset = le.Uint16(b[18:])
	case 2, 9:
		var start uint64
		var frag, fragOff uint32
		if kind == 2 {
			b, err := read(16)
			if err != nil {
				return Inode{}, err
			}
			start, frag, fragOff, in.Size, in.Nlink = uint64(le.Uint32(b)), le.Uint32(b[4:]), le.Uint32(b[8:]), uint64(le.Uint32(b[12:])), 1
		} else {
			b, err := read(40)
			if err != nil {
				return Inode{}, err
			}
			start, in.Size, in.Nlink = le.Uint64(b), le.Uint64(b[8:]), le.Uint32(b[24:])
			frag, fragOff = le.Uint32(b[28:]), le.Uint32(b[32:])
		}
		in.Type = File
		if err := fs.fileBlocks(&in, start, frag, fragOff, read); err != nil {
			return Inode{}, err
		}
	case 3, 10:
		b, err := read(8)
		if err != nil {
			return Inode{}, err
		}
		in.Type, in.Nlink = Symlink, le.Uint32(b)
		n := le.Uint32(b[4:])
		if n == 0 || n > 65536 {
			return Inode{}, bad("a symbolic link of %d bytes", n)
		}
		t, err := read(int(n))
		if err != nil {
			return Inode{}, err
		}
		if strings.IndexByte(string(t), 0) >= 0 {
			return Inode{}, bad("a symbolic link with a NUL in it")
		}
		in.Target = string(t)
	case 4, 5, 11, 12:
		b, err := read(8)
		if err != nil {
			return Inode{}, err
		}
		in.Type, in.Nlink, in.Device = BlockDev, le.Uint32(b), le.Uint32(b[4:])
		if kind == 5 || kind == 12 {
			in.Type = CharDev
		}
	case 6, 7, 13, 14:
		b, err := read(4)
		if err != nil {
			return Inode{}, err
		}
		in.Type, in.Nlink = Fifo, le.Uint32(b)
		if kind == 7 || kind == 14 {
			in.Type = Socket
		}
	default:
		return Inode{}, bad("inode type %d", kind)
	}
	return in, nil
}

// fileBlocks reads where a file's data is.
func (fs *Reader) fileBlocks(in *Inode, start uint64, frag, fragOff uint32, read func(int) ([]byte, error)) error {
	bs := uint64(fs.sb.BlockSize)
	n := in.Size / bs
	if frag == noFragment {
		if in.Size%bs != 0 {
			n++
		}
	} else {
		if int(frag) >= len(fs.frags) {
			return bad("inode %d names fragment %d of %d", in.Number, frag, len(fs.frags))
		}
		if in.Size%bs == 0 || uint64(fragOff)+in.Size%bs > bs {
			return bad("inode %d has %d bytes at %d of a fragment", in.Number, in.Size%bs, fragOff)
		}
		f := fs.frags[frag]
		in.Fragment, in.FragOff = &f, fragOff
	}
	// The list of blocks is in the inode table.
	if n > uint64(fs.dirTable-fs.inodeTable)/4 { //nolint:gosec // the directory table comes after the inode table
		return bad("inode %d lists %d blocks", in.Number, n)
	}
	b, err := read(4 * int(n)) //nolint:gosec // limited above
	if err != nil {
		return err
	}
	in.Blocks = make([]Block, n)
	at := start
	for i := range in.Blocks {
		blk, err := fs.block(at, binary.LittleEndian.Uint32(b[4*i:]))
		if err != nil {
			return fmt.Errorf("inode %d: %w", in.Number, err)
		}
		in.Blocks[i] = blk
		at += uint64(blk.Stored)
	}
	return nil
}

// claim records the parts of the directory table that a directory's listing
// takes. A part that another directory's listing takes too is an error; the
// same directory may be listed again.
func (fs *Reader) claim(spans []span, dir uint64) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, s := range spans {
		have := fs.listings[s.pos]
		i, _ := slices.BinarySearchFunc(have, s.from, func(e span, from int) int { return cmp.Compare(e.from, from) })
		if i < len(have) && have[i].dir == dir && have[i].from == s.from && have[i].to == s.to {
			continue
		}
		for _, other := range []int{i - 1, i} {
			if other >= 0 && other < len(have) && have[other].from < s.to && s.from < have[other].to {
				return bad("directories %#x and %#x share a part of a listing", have[other].dir, dir)
			}
		}
		s.dir = dir
		fs.listings[s.pos] = slices.Insert(have, i, s)
	}
	return nil
}

// basic is the type that a directory entry gives for an inode.
var basic = map[uint16]Type{1: Dir, 2: File, 3: Symlink, 4: BlockDev, 5: CharDev, 6: Fifo, 7: Socket}

// ReadDir lists a directory, without "." and "..". A name that is empty, is
// "." or "..", or has a slash or a NUL in it is an error, as are names out
// of order or listed twice, and a listing that has any byte of another
// directory's.
func (fs *Reader) ReadDir(dir Inode) ([]Entry, error) {
	if dir.Type != Dir {
		return nil, bad("inode %d is not a directory", dir.Number)
	}
	if dir.dirSize < 3 || dir.dirSize-3 > maxListing {
		if dir.dirSize == 3 || dir.dirSize == 0 {
			return nil, nil
		}
		return nil, bad("a directory listing of %d bytes", dir.dirSize)
	}
	size := int(dir.dirSize - 3)
	if size == 0 {
		return nil, nil
	}
	var spans []span
	c := &cursor{fs: fs, pos: fs.dirTable + int64(dir.dirBlock), offset: int(dir.dirOffset), end: fs.dirEnd, spans: &spans}
	b, err := c.read(size)
	if err != nil {
		return nil, err
	}
	if err := fs.claim(spans, dir.Ref); err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	var out []Entry
	last := ""
	for len(b) > 0 {
		if len(b) < 12 {
			return nil, bad("a directory listing ends in a header")
		}
		count, start := int(le.Uint32(b))+1, uint64(le.Uint32(b[4:]))
		b = b[12:]
		if count > 256 {
			return nil, bad("a directory header of %d entries", count)
		}
		for range count {
			if len(b) < 8 {
				return nil, bad("a directory listing ends in an entry")
			}
			offset, kind, n := uint64(le.Uint16(b)), le.Uint16(b[4:]), int(le.Uint16(b[6:]))+1
			if len(b) < 8+n {
				return nil, bad("a directory listing ends in a name")
			}
			name := string(b[8 : 8+n])
			b = b[8+n:]
			if name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
				return nil, bad("a directory has an entry named %q", name)
			}
			// mksquashfs sorts each directory's names, as bytes.
			if len(out) > 0 && name <= last {
				return nil, bad("a directory lists %q after %q", name, last)
			}
			last = name
			t, ok := basic[kind]
			if !ok {
				return nil, bad("a directory entry of type %d", kind)
			}
			if start > 0xffffffff || offset >= metaMax {
				return nil, bad("a directory entry points outside the inode table")
			}
			out = append(out, Entry{Name: name, Ref: start<<16 | offset, Type: t})
		}
	}
	return out, nil
}
