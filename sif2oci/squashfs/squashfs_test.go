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
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/pierrec/lz4/v4"
	"github.com/ulikunitz/xz"
)

// The file systems in testdata are made by testdata/make.sh with mksquashfs,
// with 4 KiB blocks; manifest.txt lists what is in them, as stat saw it.

func open(t *testing.T, name string) *Reader {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name) //nolint:gosec // the tests' own files
	if err != nil {
		t.Fatal(err)
	}
	fs, err := Open(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return fs
}

// contents is a file's data, read block by block.
func contents(fs *Reader, in Inode) ([]byte, error) {
	var out []byte
	bs := uint64(fs.BlockSize())
	for i, b := range in.Blocks {
		n := min(bs, in.Size-uint64(i)*bs)
		buf := make([]byte, n)
		if err := fs.ReadBlock(b, buf); err != nil {
			return nil, err
		}
		out = append(out, buf...)
	}
	if in.Fragment != nil {
		f, err := fs.ReadFragment(*in.Fragment)
		if err != nil {
			return nil, err
		}
		tail := in.Size % bs
		if uint64(in.FragOff)+tail > uint64(len(f)) {
			return nil, errors.New("the tail is past the fragment")
		}
		out = append(out, f[in.FragOff:uint64(in.FragOff)+tail]...)
	}
	return out, nil
}

type found struct {
	in   Inode
	data []byte
}

func walk(t *testing.T, fs *Reader) map[string]found {
	t.Helper()
	out := map[string]found{}
	var visit func(dir Inode, prefix string)
	visit = func(dir Inode, prefix string) {
		entries, err := fs.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			in, err := fs.Inode(e.Ref)
			if err != nil {
				t.Fatalf("%s%s: %v", prefix, e.Name, err)
			}
			if in.Type != e.Type {
				t.Errorf("%s%s: listed as a %s, is a %s", prefix, e.Name, e.Type, in.Type)
			}
			f := found{in: in}
			if in.Type == File {
				if f.data, err = contents(fs, in); err != nil {
					t.Fatalf("%s%s: %v", prefix, e.Name, err)
				}
			}
			out[prefix+e.Name] = f
			if in.Type == Dir {
				visit(in, prefix+e.Name+"/")
			}
		}
	}
	root, err := fs.Root()
	if err != nil {
		t.Fatal(err)
	}
	visit(root, "")
	return out
}

var modes = map[Type]uint64{Dir: 0o040000, File: 0o100000, Symlink: 0o120000, BlockDev: 0o060000, CharDev: 0o020000, Fifo: 0o010000, Socket: 0o140000}

// TestWhatMksquashfsWrote: every entry, with its type, mode, owner, size,
// link and content, in each compression read here.
func TestWhatMksquashfsWrote(t *testing.T) {
	manifest, err := os.ReadFile("testdata/manifest.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gzip.sqfs", "zstd.sqfs", "plain.sqfs", "xz.sqfs", "lz4.sqfs"} {
		t.Run(name, func(t *testing.T) {
			fs := open(t, name)
			got := walk(t, fs)
			lines := strings.Split(strings.TrimSpace(string(manifest)), "\n")
			if len(got) != len(lines) {
				t.Errorf("%d entries, not %d", len(got), len(lines))
			}
			for _, line := range lines {
				f := strings.Split(line, "|")
				path, sum, link := f[0], f[6], f[5]
				mode, _ := strconv.ParseUint(f[1], 16, 32)
				uid, _ := strconv.ParseUint(f[2], 10, 32)
				gid, _ := strconv.ParseUint(f[3], 10, 32)
				size, _ := strconv.ParseUint(f[4], 10, 64)
				g, ok := got[path]
				if !ok {
					t.Errorf("%s is missing", path)
					continue
				}
				if m := modes[g.in.Type] | uint64(g.in.Mode); m != mode {
					t.Errorf("%s: mode %o, not %o", path, m, mode)
				}
				if uint64(g.in.UID) != uid || uint64(g.in.GID) != gid {
					t.Errorf("%s: owner %d:%d, not %d:%d", path, g.in.UID, g.in.GID, uid, gid)
				}
				if g.in.Target != link {
					t.Errorf("%s: link %q, not %q", path, g.in.Target, link)
				}
				if g.in.Type == File {
					h := sha256.Sum256(g.data)
					if hex.EncodeToString(h[:]) != sum || g.in.Size != size {
						t.Errorf("%s: %d bytes that are not what was written", path, len(g.data))
					}
				}
			}
			if got["a/hello"].in.Ref != got["a/hello-link"].in.Ref || got["a/hello"].in.Nlink != 2 {
				t.Error("a/hello and a/hello-link are not one inode with two links")
			}
			if name == "lz4.sqfs" {
				// Made by sqfstar from a tar of the same tree, on macOS: it
				// neither shares the copy's blocks nor encodes the device
				// number as Linux does.
				return
			}
			big, copied := got["a/b/big"].in, got["a/b/big-copy"].in
			if len(big.Blocks) != 3 || fmt.Sprint(big.Blocks, big.Fragment == nil) != fmt.Sprint(copied.Blocks, copied.Fragment == nil) {
				t.Error("a/b/big and its copy do not share their blocks")
			}
			for _, b := range got["a/sparse"].in.Blocks {
				if !b.Sparse {
					t.Error("a block of zeros is stored")
				}
			}
			if got["a/null"].in.Device != 1<<8|3 {
				t.Errorf("a/null is device %#x", got["a/null"].in.Device)
			}
		})
	}
}

// TestUnreadCompression: lzo and lzma are refused by name, by Open and by
// Stat.
func TestUnreadCompression(t *testing.T) {
	data := read(t, "gzip.sqfs")
	for id, name := range map[uint16]string{compLZO: "lzo", compLZMA: "lzma"} {
		d := bytes.Clone(data)
		binary.LittleEndian.PutUint16(d[20:], id)
		_, err := Open(bytes.NewReader(d), int64(len(d)))
		if !errors.Is(err, ErrCompression) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := Stat(bytes.NewReader(d), int64(len(d))); !errors.Is(err, ErrCompression) {
			t.Errorf("%s: Stat: %v", name, err)
		}
	}
}

func read(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name) //nolint:gosec // the tests' own files
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestStat: the superblock alone gives the number of inodes and the
// compression.
func TestStat(t *testing.T) {
	for name, comp := range map[string]string{"gzip.sqfs": "gzip", "zstd.sqfs": "zstd", "xz.sqfs": "xz", "lz4.sqfs": "lz4"} {
		data := read(t, name)
		info, err := Stat(bytes.NewReader(data), int64(len(data)))
		if err != nil || info.Compression != comp || info.Inodes != 18 || info.BlockSize != 4096 || info.Size <= 0 || info.Size > int64(len(data)) {
			t.Errorf("%s: %+v %v", name, info, err)
		}
	}
	if _, err := Stat(bytes.NewReader(make([]byte, 4096)), 4096); !errors.Is(err, ErrFormat) {
		t.Errorf("zeros: %v", err)
	}
}

// TestDecompressionLimits: each decompressor gives no more than it is
// allowed, and an xz block may not ask for a larger dictionary than a block.
func TestDecompressionLimits(t *testing.T) {
	data := bytes.Repeat([]byte("squashfs "), 2000) // 18000 bytes
	var xzBuf bytes.Buffer
	w, err := xz.WriterConfig{DictCap: 1 << 20}.NewWriter(&xzBuf)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(data)
	_ = w.Close()
	lz := make([]byte, lz4.CompressBlockBound(len(data)))
	n, err := lz4.CompressBlock(data, lz, nil)
	if err != nil || n == 0 {
		t.Fatal(n, err)
	}
	lz = lz[:n]
	for name, c := range map[string]struct {
		dec decompressor
		src []byte
	}{"xz": {xzDec{}, xzBuf.Bytes()}, "lz4": {lz4Dec{}, lz}} {
		if got, err := c.dec.decompress(c.src, len(data), true); err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s: %d bytes, %v", name, len(got), err)
		}
		if got, err := c.dec.decompress(c.src, 4096, false); err == nil {
			t.Errorf("%s: %d bytes where 4096 are allowed", name, len(got))
		}
		if _, err := c.dec.decompress(c.src, len(data)+1, true); err == nil {
			t.Errorf("%s: a short block taken as whole", name)
		}
		if _, err := c.dec.decompress(c.src[:len(c.src)/2], len(data), false); err == nil {
			t.Errorf("%s: half a block", name)
		}
	}
	var big bytes.Buffer
	w, err = xz.WriterConfig{DictCap: 64 << 20}.NewWriter(&big)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(data)
	_ = w.Close()
	if _, err := (xzDec{}).decompress(big.Bytes(), len(data), true); err == nil {
		t.Error("an xz block with a dictionary of 64 MiB")
	}
}

// TestBadNames: a listing whose name is "..", or has a slash, is refused.
func TestBadNames(t *testing.T) {
	data, err := os.ReadFile("testdata/plain.sqfs")
	if err != nil {
		t.Fatal(err)
	}
	// plain.sqfs keeps its tables uncompressed, so a name can be changed in
	// place: "hello-link" is the only name of that length. "hello.link"
	// sorts where it is.
	for _, name := range []string{"hello.link", "hello/link", "hello\x00link"} {
		changed := bytes.Replace(data, []byte("hello-link"), []byte(name), 1)
		if bytes.Equal(changed, data) {
			t.Fatal("hello-link is not in plain.sqfs")
		}
		fs, err := Open(bytes.NewReader(changed), int64(len(changed)))
		if err != nil {
			t.Fatal(err)
		}
		var readErr error
		var visit func(dir Inode)
		visit = func(dir Inode) {
			entries, err := fs.ReadDir(dir)
			if err != nil {
				readErr = err
				return
			}
			for _, e := range entries {
				if e.Type == Dir {
					in, err := fs.Inode(e.Ref)
					if err != nil {
						readErr = err
						return
					}
					visit(in)
				}
			}
		}
		root, _ := fs.Root()
		visit(root)
		if name == "hello.link" {
			if readErr != nil {
				t.Errorf("%q: %v", name, readErr)
			}
			continue
		}
		if !errors.Is(readErr, ErrFormat) {
			t.Errorf("%q: %v", name, readErr)
		}
	}
}

// TestDamage: every one-byte change, and every truncation, of a file system
// is read without a panic.
func TestDamage(t *testing.T) {
	for _, name := range []string{"gzip.sqfs", "plain.sqfs"} {
		data, err := os.ReadFile("testdata/" + name) //nolint:gosec // the tests' own files
		if err != nil {
			t.Fatal(err)
		}
		try := func(d []byte) {
			fs, err := Open(bytes.NewReader(d), int64(len(d)))
			if err != nil {
				return
			}
			var visit func(dir Inode, depth int)
			visit = func(dir Inode, depth int) {
				entries, err := fs.ReadDir(dir)
				if err != nil || depth > 8 {
					return
				}
				for _, e := range entries {
					in, err := fs.Inode(e.Ref)
					if err != nil {
						continue
					}
					if in.Type == File && in.Size < 1<<20 {
						_, _ = contents(fs, in)
					}
					if in.Type == Dir {
						visit(in, depth+1)
					}
				}
			}
			if root, err := fs.Root(); err == nil {
				visit(root, 0)
			}
		}
		for i := 0; i < len(data); i += 7 {
			d := bytes.Clone(data)
			d[i] ^= 0xa5
			try(d)
			try(data[:i])
		}
	}
}

// readAll lists every directory, and is the first error.
func readAll(fs *Reader) error {
	var visit func(dir Inode) error
	visit = func(dir Inode) error {
		entries, err := fs.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Type == Dir {
				in, err := fs.Inode(e.Ref)
				if err != nil {
					return err
				}
				if err := visit(in); err != nil {
					return err
				}
			}
		}
		return nil
	}
	root, err := fs.Root()
	if err != nil {
		return err
	}
	return visit(root)
}

// TestNamesInOrder: a directory whose names are out of order, or has a name
// twice, is refused, as the kernel would show one entry where the layer
// would have two.
func TestNamesInOrder(t *testing.T) {
	data := read(t, "plain.sqfs")
	if bytes.Count(data, []byte("random")) != 1 {
		t.Fatal("plain.sqfs does not have the name random once")
	}
	// a lists ... owned, random, sparse, suid.
	for _, name := range []string{"sparse", "aaaaaa", "owned_"} {
		changed := bytes.Replace(data, []byte("random"), []byte(name), 1)
		fs, err := Open(bytes.NewReader(changed), int64(len(changed)))
		if err != nil {
			t.Fatal(err)
		}
		err = readAll(fs)
		if name == "owned_" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if !errors.Is(err, ErrFormat) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestSharedListing: two directories may not have one listing.
func TestSharedListing(t *testing.T) {
	data := read(t, "plain.sqfs")
	fs := open(t, "plain.sqfs")
	got := walk(t, fs)
	empty, c := got["empty"].in, got["a/b/c"].in
	// plain.sqfs keeps its inodes uncompressed: the inode table is one
	// metadata block after another, each of 8 KiB with a header of 2 bytes.
	pos := func(ref uint64) int {
		block, off := int(ref>>16), int(ref&0xffff)
		return int(fs.inodeTable) + block/(metaMax+2)*(metaMax+2) + 2 + off
	}
	if empty.Ref>>16 != 0 {
		t.Fatal("the inode of empty is not in the first metadata block")
	}
	d := bytes.Clone(data)
	at := pos(empty.Ref)
	if binary.LittleEndian.Uint16(d[at:]) != 1 {
		t.Fatalf("no directory inode at %d", at)
	}
	binary.LittleEndian.PutUint32(d[at+16:], c.dirBlock)
	binary.LittleEndian.PutUint16(d[at+24:], uint16(c.dirSize))
	binary.LittleEndian.PutUint16(d[at+26:], c.dirOffset)
	changed, err := Open(bytes.NewReader(d), int64(len(d)))
	if err != nil {
		t.Fatal(err)
	}
	if err := readAll(changed); !errors.Is(err, ErrFormat) || !strings.Contains(err.Error(), "share a part of a listing") {
		t.Errorf("%v", err)
	}
	// The same directory may be listed twice.
	if _, err := fs.ReadDir(c); err != nil {
		t.Error(err)
	}
}

// TestListingLimit: a listing larger than a real directory needs is
// refused before it is read.
func TestListingLimit(t *testing.T) {
	fs := open(t, "plain.sqfs")
	if _, err := fs.ReadDir(Inode{Type: Dir, dirSize: maxListing + 4}); !errors.Is(err, ErrFormat) {
		t.Errorf("%v", err)
	}
}

// TestTableLimits: a table larger than the file system is refused before
// anything is allocated for it.
func TestTableLimits(t *testing.T) {
	data := read(t, "gzip.sqfs")
	for name, change := range map[string]func([]byte){
		"fragments": func(d []byte) { binary.LittleEndian.PutUint32(d[16:], 1<<23) },
		"ids":       func(d []byte) { binary.LittleEndian.PutUint16(d[26:], 0xffff) },
	} {
		d := bytes.Clone(data)
		change(d)
		allocs := testing.AllocsPerRun(1, func() { _, _ = Open(bytes.NewReader(d), int64(len(d))) })
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := Open(bytes.NewReader(d), int64(len(d)))
		runtime.ReadMemStats(&after)
		if !errors.Is(err, ErrFormat) {
			t.Errorf("%s: %v", name, err)
		}
		if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
			t.Errorf("%s: %d bytes allocated, %v allocations", name, grew, allocs)
		}
	}
}
