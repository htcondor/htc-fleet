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

// Package squashfs reads a squashfs 4.0 file system: its directories, its
// inodes, and where the data of each file is, block by block, so that a file
// system can be read in the order its data is stored and each block given up
// once nothing more needs it.
//
// It reads what it is given as untrusted: every size is checked before it is
// used, and no block decompresses to more than the format allows. Extended
// attributes are not read.
package squashfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
)

// Compressions, as the superblock numbers them
const (
	compGzip = 1
	compLZMA = 2
	compLZO  = 3
	compXZ   = 4
	compLZ4  = 5
	compZstd = 6
)

const (
	magic         = 0x73717368
	superSize     = 96
	metaMax       = 8192
	noFragment    = 0xffffffff
	uncompressedB = 1 << 24 // in a data block's size
	// maxListing is the most bytes of one directory's listing: some 300,000
	// entries with names of 20 bytes.
	maxListing   = 8 << 20
	maxIDs       = 1 << 16
	maxFragments = 1 << 24
	// maxMeta is how many decompressed metadata blocks are kept, 64 MiB.
	maxMeta      = 1 << 13
	flagNoFrags  = 0x0010
	flagCompOpts = 0x0400
)

var compNames = map[uint16]string{compGzip: "gzip", compLZMA: "lzma", compLZO: "lzo", compXZ: "xz", compLZ4: "lz4", compZstd: "zstd"}

// ErrFormat is a file system that is not as the format says.
var ErrFormat = errors.New("not a valid squashfs file system")

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrFormat, fmt.Sprintf(format, a...))
}

type superblock struct {
	Magic        uint32
	Inodes       uint32
	Mtime        uint32
	BlockSize    uint32
	Fragments    uint32
	Compression  uint16
	BlockLog     uint16
	Flags        uint16
	IDs          uint16
	Major, Minor uint16
	RootRef      uint64
	BytesUsed    uint64
	IDTable      uint64
	XattrTable   uint64
	InodeTable   uint64
	DirTable     uint64
	FragTable    uint64
	ExportTable  uint64
}

// Reader reads one file system. Its methods may be called at the same time.
type Reader struct {
	r     io.ReaderAt
	sb    superblock
	size  int64
	dec   decompressor
	ids   []uint32
	frags []Block

	inodeTable, dirTable, dirEnd int64

	mu   sync.Mutex
	meta map[int64]metaBlock // metadata blocks read so far, by position
	// listings are the parts of the directory table that the directories
	// listed so far take, by metadata block, in order: no two directories
	// share any part of one.
	listings map[int64][]span
}

// span is a directory's part of a metadata block, from one byte to before
// another.
type span struct {
	pos      int64 // of the metadata block
	from, to int
	dir      uint64 // the directory's inode
}

type metaBlock struct {
	data []byte
	next int64
}

// Open reads a file system's superblock and tables. size is how many bytes
// of r belong to it.
func Open(r io.ReaderAt, size int64) (*Reader, error) {
	sb, err := readSuper(r, size)
	if err != nil {
		return nil, err
	}
	fs := &Reader{r: r, sb: sb, size: signed(sb.BytesUsed), meta: map[int64]metaBlock{}, listings: map[int64][]span{},
		inodeTable: signed(sb.InodeTable), dirTable: signed(sb.DirTable), dirEnd: signed(sb.BytesUsed)}
	if sb.Flags&flagNoFrags == 0 && sb.Fragments > 0 && sb.FragTable > sb.DirTable && sb.FragTable < sb.BytesUsed {
		fs.dirEnd = signed(sb.FragTable)
	}
	if fs.dec, err = newDecompressor(sb.Compression); err != nil {
		return nil, err
	}
	if sb.IDs == 0 {
		return nil, bad("no user or group numbers")
	}
	ids, err := fs.table(signed(sb.IDTable), int(sb.IDs), 4)
	if err != nil {
		return nil, fmt.Errorf("the id table: %w", err)
	}
	fs.ids = make([]uint32, sb.IDs)
	for i := range fs.ids {
		fs.ids[i] = binary.LittleEndian.Uint32(ids[4*i:])
	}
	if err := fs.readFragments(); err != nil {
		return nil, err
	}
	return fs, nil
}

func readSuper(r io.ReaderAt, size int64) (superblock, error) {
	var raw [superSize]byte
	if _, err := r.ReadAt(raw[:], 0); err != nil {
		return superblock{}, fmt.Errorf("reading the superblock: %w", err)
	}
	var sb superblock
	if _, err := binary.Decode(raw[:], binary.LittleEndian, &sb); err != nil {
		return superblock{}, err
	}
	return sb, check(sb, size)
}

// Info is what a file system's superblock says of it.
type Info struct {
	Inodes      uint32
	Compression string
	BlockSize   uint32
	Size        int64 // bytes used
	DataEnd     int64 // where the data blocks end, as Reader.DataEnd
}

// Stat reads a file system's superblock alone, and refuses one that Open
// would refuse for its superblock or its compression.
func Stat(r io.ReaderAt, size int64) (Info, error) {
	sb, err := readSuper(r, size)
	if err != nil {
		return Info{}, err
	}
	if _, err := newDecompressor(sb.Compression); err != nil {
		return Info{}, err
	}
	return Info{Inodes: sb.Inodes, Compression: compNames[sb.Compression], BlockSize: sb.BlockSize, Size: signed(sb.BytesUsed),
		DataEnd: signed(sb.InodeTable)}, nil
}

// check refuses a superblock whose numbers do not fit together.
func check(sb superblock, size int64) error {
	switch {
	case sb.Magic != magic:
		return bad("no squashfs magic")
	case sb.Major != 4 || sb.Minor != 0:
		return bad("version %d.%d, not 4.0", sb.Major, sb.Minor)
	case sb.BlockLog < 12 || sb.BlockLog > 20 || sb.BlockSize != 1<<sb.BlockLog:
		return bad("block size %d", sb.BlockSize)
	case size < superSize || sb.BytesUsed > uint64(size) || sb.BytesUsed < superSize:
		return bad("%d bytes used of %d", sb.BytesUsed, size)
	}
	for _, t := range []uint64{sb.InodeTable, sb.DirTable, sb.IDTable} {
		if t < superSize || t >= sb.BytesUsed {
			return bad("a table is outside the file system")
		}
	}
	if sb.InodeTable >= sb.DirTable {
		return bad("the inode table does not come before the directory table")
	}
	return nil
}

// readFragments reads where each fragment block is.
func (fs *Reader) readFragments() error {
	if fs.sb.Flags&flagNoFrags == 0 && fs.sb.Fragments > 0 {
		if fs.sb.Fragments > maxFragments || fs.sb.FragTable < superSize || fs.sb.FragTable >= fs.sb.BytesUsed {
			return bad("%d fragments", fs.sb.Fragments)
		}
		frags, err := fs.table(signed(fs.sb.FragTable), int(fs.sb.Fragments), 16)
		if err != nil {
			return fmt.Errorf("the fragment table: %w", err)
		}
		fs.frags = make([]Block, fs.sb.Fragments)
		for i := range fs.frags {
			e := frags[16*i:]
			b, err := fs.block(binary.LittleEndian.Uint64(e), binary.LittleEndian.Uint32(e[8:]))
			if err != nil {
				return fmt.Errorf("fragment %d: %w", i, err)
			}
			if b.Sparse {
				return bad("fragment %d is empty", i)
			}
			fs.frags[i] = b
		}
	}
	return nil
}

// Inodes is how many inodes the superblock says the file system has.
func (fs *Reader) Inodes() uint32 { return fs.sb.Inodes }

// Compression is the name of the file system's compression.
func (fs *Reader) Compression() string { return compNames[fs.sb.Compression] }

// BlockSize is the size of a data block, uncompressed.
func (fs *Reader) BlockSize() uint32 { return fs.sb.BlockSize }

// Size is how many bytes the file system takes.
func (fs *Reader) Size() int64 { return fs.size }

// DataEnd is where the data blocks end: no block is at or after it.
func (fs *Reader) DataEnd() int64 { return fs.inodeTable }

// signed is a position or size that has been found to be within the file
// system, or one too large to be, which then fails the next check.
func signed(u uint64) int64 {
	if u > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(u) //nolint:gosec // checked above
}

// readAt reads exactly len(b) bytes at off, all within the file system.
func (fs *Reader) readAt(b []byte, off int64) error {
	if off < 0 || off > fs.size || int64(len(b)) > fs.size-off {
		return bad("%d bytes at %d are outside the file system", len(b), off)
	}
	_, err := fs.r.ReadAt(b, off)
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// metaBlock is the metadata block at pos, decompressed, and where the next
// one starts.
func (fs *Reader) metaBlock(pos int64) (metaBlock, error) {
	fs.mu.Lock()
	m, ok := fs.meta[pos]
	fs.mu.Unlock()
	if ok {
		return m, nil
	}
	var head [2]byte
	if err := fs.readAt(head[:], pos); err != nil {
		return metaBlock{}, err
	}
	h := binary.LittleEndian.Uint16(head[:])
	stored := int(h & 0x7fff)
	if stored == 0 || stored > metaMax {
		return metaBlock{}, bad("a metadata block of %d bytes", stored)
	}
	raw := make([]byte, stored)
	if err := fs.readAt(raw, pos+2); err != nil {
		return metaBlock{}, err
	}
	data := raw
	if h&0x8000 == 0 {
		var err error
		if data, err = fs.dec.decompress(raw, metaMax, false); err != nil {
			return metaBlock{}, fmt.Errorf("a metadata block at %d: %w", pos, err)
		}
	}
	m = metaBlock{data: data, next: pos + 2 + int64(stored)}
	fs.mu.Lock()
	if len(fs.meta) >= maxMeta {
		clear(fs.meta)
	}
	fs.meta[pos] = m
	fs.mu.Unlock()
	return m, nil
}

// cursor reads metadata from where it is, on into the blocks that follow,
// but not to or beyond end. With spans set, it adds the parts of blocks it
// reads.
type cursor struct {
	fs     *Reader
	pos    int64
	offset int
	end    int64
	spans  *[]span
}

func (c *cursor) read(n int) ([]byte, error) {
	out := make([]byte, 0, min(n, 1<<20))
	for len(out) < n {
		if c.pos >= c.end {
			return nil, bad("metadata runs past its table")
		}
		m, err := c.fs.metaBlock(c.pos)
		if err != nil {
			return nil, err
		}
		if c.offset > len(m.data) {
			return nil, bad("an offset of %d in a metadata block of %d bytes", c.offset, len(m.data))
		}
		if c.offset == len(m.data) {
			c.pos, c.offset = m.next, 0
			continue
		}
		take := min(n-len(out), len(m.data)-c.offset)
		out = append(out, m.data[c.offset:c.offset+take]...)
		if c.spans != nil {
			*c.spans = append(*c.spans, span{pos: c.pos, from: c.offset, to: c.offset + take})
		}
		c.offset += take
	}
	return out, nil
}

// table reads a table of count entries of size bytes, which the format keeps
// in metadata blocks, one after another, whose positions are listed at
// start. A table is never larger than the file system: its entries each
// describe something stored in it.
func (fs *Reader) table(start int64, count, size int) ([]byte, error) {
	total := int64(count) * int64(size)
	if count < 0 || size <= 0 || total > fs.size {
		return nil, bad("a table of %d entries of %d bytes in a file system of %d bytes", count, size, fs.size)
	}
	blocks := (total + metaMax - 1) / metaMax
	index := make([]byte, 8*blocks)
	if err := fs.readAt(index, start); err != nil {
		return nil, err
	}
	var out []byte
	next := int64(superSize)
	for i := range blocks {
		pos := signed(binary.LittleEndian.Uint64(index[8*i:]))
		if pos >= fs.size || pos < next {
			return nil, bad("a table's block is outside the file system, or not after the one before")
		}
		m, err := fs.metaBlock(pos)
		if err != nil {
			return nil, err
		}
		if i < blocks-1 && len(m.data) != metaMax {
			return nil, bad("a table's block of %d bytes is not full", len(m.data))
		}
		out = append(out, m.data...)
		next = m.next
	}
	if int64(len(out)) < total {
		return nil, bad("a table has %d bytes, not %d", len(out), total)
	}
	return out[:total], nil
}

// Block is a data block or a fragment block as it is stored.
type Block struct {
	Offset     int64  // in the file system
	Stored     uint32 // bytes in the file system; 0 for a block of zeros that is not stored
	Compressed bool
	Sparse     bool
}

func (fs *Reader) block(offset uint64, size uint32) (Block, error) {
	b := Block{Offset: signed(offset), Stored: size &^ uncompressedB, Compressed: size&uncompressedB == 0}
	if size&^(uncompressedB|(uncompressedB-1)) != 0 {
		return Block{}, bad("a block's size is %#x", size)
	}
	if b.Stored == 0 {
		b.Sparse, b.Compressed = true, false
		return b, nil
	}
	if b.Stored > fs.sb.BlockSize || b.Offset < superSize || b.Offset >= fs.DataEnd() || b.Offset+int64(b.Stored) > fs.DataEnd() {
		return Block{}, bad("a block of %d bytes at %d", b.Stored, offset)
	}
	return b, nil
}

// ReadBlock is a data block, decompressed into buf, which it must fill
// exactly.
func (fs *Reader) ReadBlock(b Block, buf []byte) error {
	if b.Sparse {
		clear(buf)
		return nil
	}
	raw := make([]byte, b.Stored)
	if err := fs.readAt(raw, b.Offset); err != nil {
		return err
	}
	if !b.Compressed {
		if len(raw) != len(buf) {
			return bad("a block of %d bytes where %d are expected", len(raw), len(buf))
		}
		copy(buf, raw)
		return nil
	}
	out, err := fs.dec.decompress(raw, len(buf), true)
	if err != nil {
		return fmt.Errorf("the block at %d: %w", b.Offset, err)
	}
	copy(buf, out)
	return nil
}

// ReadFragment is a fragment block, decompressed.
func (fs *Reader) ReadFragment(b Block) ([]byte, error) {
	raw := make([]byte, b.Stored)
	if err := fs.readAt(raw, b.Offset); err != nil {
		return nil, err
	}
	if !b.Compressed {
		return raw, nil
	}
	out, err := fs.dec.decompress(raw, int(fs.sb.BlockSize), false)
	if err != nil {
		return nil, fmt.Errorf("the fragment block at %d: %w", b.Offset, err)
	}
	return out, nil
}
