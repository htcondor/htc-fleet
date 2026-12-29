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
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/sif2oci/internal/siftest"
	"github.com/htcondor/htc-fleet/sif2oci/squashfs"
)

// listed is the plan of a file system that siftest.Build writes, or the
// error.
func listed(t *testing.T, inodes []siftest.Inode, declared int) (*plan, error) {
	t.Helper()
	data := siftest.Build(inodes, declared)
	fs, err := squashfs.Open(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return walk(fs)
}

// root is a root directory that lists each inode after it by a name of its
// own, and those inodes: a file for each count of links.
func root(nlinks ...uint32) []siftest.Inode {
	inodes := []siftest.Inode{{Dir: true}}
	for i, n := range nlinks {
		inodes[0].Entries = append(inodes[0].Entries, siftest.Entry{Name: fmt.Sprintf("f%d", i), Inode: i + 1})
		inodes = append(inodes, siftest.Inode{Nlink: n})
	}
	return inodes
}

// TestInodesBeyondTheSuperblock: a file system that lists more inodes than
// its superblock gives is refused.
func TestInodesBeyondTheSuperblock(t *testing.T) {
	inodes := root(1, 1, 1, 1, 1)
	if _, err := listed(t, inodes, len(inodes)); err != nil {
		t.Error(err)
	}
	_, err := listed(t, inodes, len(inodes)-1)
	if !errors.Is(err, squashfs.ErrFormat) || !strings.Contains(err.Error(), "more than the 5 inodes its superblock gives") {
		t.Errorf("%v", err)
	}
}

// TestNamesOfAnInode: a file has at most as many names as links; the names
// after the first are hard links.
func TestNamesOfAnInode(t *testing.T) {
	names := func(nlink uint32, n int) []siftest.Inode {
		inodes := []siftest.Inode{{Dir: true}, {Nlink: nlink}}
		for i := range n {
			inodes[0].Entries = append(inodes[0].Entries, siftest.Entry{Name: fmt.Sprintf("n%d", i), Inode: 1})
		}
		return inodes
	}
	p, err := listed(t, names(3, 3), -1)
	if err != nil || len(p.files) != 1 || strings.Join(p.files[0].links, " ") != "n1 n2" {
		t.Fatalf("%v", err)
	}
	for _, c := range []struct {
		name     string
		inodes   []siftest.Inode
		declared int
		says     string
	}{
		{"more names than links", names(2, 3), -1, "has 2 links and more names"},
		{"two names of one link", names(1, 2), -1, "more than the 2 inodes"},
		{"two names of one link, with inodes to spare", names(1, 2), 100, "an inode of one link has more than one name"},
	} {
		if _, err := listed(t, c.inodes, c.declared); !errors.Is(err, squashfs.ErrFormat) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// TestManyNamesInPartsOfOneListing: directories that each list a part of
// one long listing, every name the same file of one link, are refused while
// the file system is listed.
func TestManyNamesInPartsOfOneListing(t *testing.T) {
	const dirs, perDir = 50, 200
	inodes := []siftest.Inode{{Dir: true}}
	long := dirs + 1
	for d := range dirs {
		inodes[0].Entries = append(inodes[0].Entries, siftest.Entry{Name: fmt.Sprintf("d%03d", d), Inode: d + 1})
		inodes = append(inodes, siftest.Inode{Dir: true, Window: &siftest.Window{Of: long, From: d * perDir, To: (d + 1) * perDir}})
	}
	inodes = append(inodes, siftest.Inode{Dir: true}, siftest.Inode{})
	for k := range dirs * perDir {
		inodes[long].Entries = append(inodes[long].Entries, siftest.Entry{Name: fmt.Sprintf("n%06d", k), Inode: long + 1})
	}
	for _, c := range []struct {
		declared int
		says     string
	}{
		{-1, "more than the 53 inodes its superblock gives"},
		{1 << 20, "an inode of one link has more than one name"},
	} {
		data := siftest.Build(inodes, c.declared)
		_, err := Write(io.Discard, bytes.NewReader(data), int64(len(data)), Image{}, Options{})
		if !errors.Is(err, squashfs.ErrFormat) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%d inodes: %v", c.declared, err)
		}
	}
}

// TestBlocksOfAllFiles: the files may list at most one block for every
// blocksPerByte bytes of the file system, or fewBlocks.
func TestBlocksOfAllFiles(t *testing.T) {
	inodes := root(1, 1)
	inodes[1].Blocks, inodes[2].Blocks = 100, 100
	if _, err := listed(t, inodes, -1); err != nil {
		t.Error(err)
	}
	defer func(n int) { fewBlocks = n }(fewBlocks)
	fewBlocks = 150
	if _, err := listed(t, inodes, -1); err == nil || !strings.Contains(err.Error(), "list more than 150 blocks") {
		t.Errorf("%v", err)
	}
	// A file with more than one name counts once.
	inodes = []siftest.Inode{{Dir: true, Entries: []siftest.Entry{{Name: "a", Inode: 1}, {Name: "b", Inode: 1}}}, {Nlink: 2, Blocks: 100}}
	if _, err := listed(t, inodes, -1); err != nil {
		t.Error(err)
	}
}
