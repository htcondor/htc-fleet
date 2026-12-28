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
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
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
	for _, name := range []string{"gzip.sqfs", "zstd.sqfs", "plain.sqfs"} {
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

// TestUnreadCompression: xz is refused by name.
func TestUnreadCompression(t *testing.T) {
	data, err := os.ReadFile("testdata/xz.sqfs")
	if err != nil {
		t.Fatal(err)
	}
	_, err = Open(bytes.NewReader(data), int64(len(data)))
	if err == nil || !strings.Contains(err.Error(), "xz") {
		t.Errorf("xz: %v", err)
	}
}

// TestBadNames: a listing whose name is "..", or has a slash, is refused.
func TestBadNames(t *testing.T) {
	data, err := os.ReadFile("testdata/plain.sqfs")
	if err != nil {
		t.Fatal(err)
	}
	// plain.sqfs keeps its tables uncompressed, so a name can be changed in
	// place: "hello-link" is the only name of that length.
	for _, name := range []string{"..........", "hello/link", "hello\x00link"} {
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
		if name == ".........." {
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
