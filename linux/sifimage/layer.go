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

package sifimage

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/linux/squashfs"
)

// Apptainer's action for "apptainer exec": it sources the image's
// /.singularity.d/env/*.sh and runs its arguments, so the converted image
// runs a command as "apptainer exec IMAGE COMMAND" does.
const execAction = "/.singularity.d/actions/exec"

const (
	maxEntries = 1 << 22
	maxPath    = 4096
	maxDepth   = 512
)

// Options are how an image is converted.
type Options struct {
	// Punch gives up bytes of the .sif file, from offset for length, once
	// nothing more will be read there; nil keeps them.
	Punch func(offset, length int64) error
	// Workers decompress blocks at the same time; 0 is one for each CPU.
	Workers int
	// Arch is the image's architecture if the .sif image does not say.
	Arch string
	// Room is told the layer's size before anything is written; its error
	// stops the conversion.
	Room func(layer int64) error
	page int64 // for tests: what the file system frees at a time
}

// Image is how a converted image is named and labelled.
type Image struct {
	Tags   []string
	Labels map[string]string
}

// Result says what was converted.
type Result struct {
	DiffID    string // of the layer
	LayerSize int64
	Files     int   // entries in the layer
	Dropped   int   // device nodes, sockets and whiteouts left out
	Punched   int64 // bytes given up
	Arch      string
}

// entry is a path and what is there; links are a file's other names.
type entry struct {
	path  string
	in    squashfs.Inode
	links []string
}

// plan is what goes into the layer, in order.
type plan struct {
	dirs, others, files []*entry
	dropped             int
	has                 map[string]bool
}

// walk lists the file system. A name that would leave the root, a loop of
// directories and an entry whose inode is of another type than its
// directory says are errors.
func walk(fs *squashfs.Reader) (*plan, error) {
	root, err := fs.Root()
	if err != nil {
		return nil, err
	}
	p := &plan{has: map[string]bool{}}
	byRef := map[uint64]*entry{}
	seenDirs := map[uint64]bool{root.Ref: true}
	type todo struct {
		dir    squashfs.Inode
		prefix string
		depth  int
	}
	stack := []todo{{root, "", 0}}
	count := 0
	for len(stack) > 0 {
		t := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		list, err := fs.ReadDir(t.dir)
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			path := t.prefix + e.Name
			if count++; count > maxEntries {
				return nil, fmt.Errorf("the image has more than %d entries", maxEntries)
			}
			if len(path) > maxPath {
				return nil, fmt.Errorf("the image has a path of %d bytes", len(path))
			}
			if strings.HasPrefix(e.Name, ".wh.") {
				p.dropped++
				continue
			}
			if f, ok := byRef[e.Ref]; ok && e.Type == squashfs.File {
				f.links = append(f.links, path)
				p.has[path] = true
				continue
			}
			in, err := fs.Inode(e.Ref)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if in.Type != e.Type {
				return nil, fmt.Errorf("%s: %w: listed as a %s but is a %s", path, squashfs.ErrFormat, e.Type, in.Type)
			}
			p.has[path] = true
			switch in.Type {
			case squashfs.Dir:
				if seenDirs[in.Ref] {
					return nil, fmt.Errorf("%s: %w: a directory is listed twice", path, squashfs.ErrFormat)
				}
				if t.depth+1 > maxDepth {
					return nil, fmt.Errorf("the image has directories deeper than %d", maxDepth)
				}
				seenDirs[in.Ref] = true
				p.dirs = append(p.dirs, &entry{path: path, in: in})
				stack = append(stack, todo{in, path + "/", t.depth + 1})
			case squashfs.File:
				f := &entry{path: path, in: in}
				byRef[e.Ref] = f
				p.files = append(p.files, f)
			case squashfs.Symlink, squashfs.Fifo:
				p.others = append(p.others, &entry{path: path, in: in})
			default:
				p.dropped++
			}
		}
	}
	// Files in the order of their data, so that the image is read from the
	// start to the end.
	sort.SliceStable(p.files, func(i, j int) bool { return dataStart(p.files[i].in) < dataStart(p.files[j].in) })
	return p, nil
}

func dataStart(in squashfs.Inode) int64 {
	for _, b := range in.Blocks {
		if !b.Sparse {
			return b.Offset
		}
	}
	if in.Fragment != nil {
		return in.Fragment.Offset
	}
	return 0
}

func header(path string, in squashfs.Inode) *tar.Header {
	h := &tar.Header{Name: path, Mode: int64(in.Mode), Uid: int(in.UID), Gid: int(in.GID), ModTime: time.Unix(int64(in.Mtime), 0)}
	switch in.Type {
	case squashfs.Dir:
		h.Typeflag, h.Name = tar.TypeDir, path+"/"
	case squashfs.File:
		// As Apptainer mounts the image nosuid
		h.Typeflag, h.Size, h.Mode = tar.TypeReg, int64(in.Size), h.Mode&^0o6000 //nolint:gosec // a size the format limits
	case squashfs.Symlink:
		h.Typeflag, h.Linkname = tar.TypeSymlink, in.Target
	case squashfs.Fifo:
		h.Typeflag = tar.TypeFifo
	}
	return h
}

// item is a header and the file whose data follows it, if any.
type item struct {
	h    *tar.Header
	file *entry
}

func (p *plan) items() []item {
	out := make([]item, 0, len(p.dirs)+len(p.others)+len(p.files))
	for _, d := range p.dirs {
		out = append(out, item{h: header(d.path, d.in)})
	}
	for _, o := range p.others {
		out = append(out, item{h: header(o.path, o.in)})
	}
	for _, f := range p.files {
		out = append(out, item{h: header(f.path, f.in), file: f})
		for _, l := range f.links {
			h := header(l, f.in)
			h.Typeflag, h.Size, h.Linkname = tar.TypeLink, 0, f.path
			out = append(out, item{h: h})
		}
	}
	return out
}

type counter struct{ n int64 }

func (c *counter) Write(b []byte) (int, error) { c.n += int64(len(b)); return len(b), nil }

// layerSize is how long the layer's tar archive will be.
func layerSize(items []item) (int64, error) {
	var total int64
	for _, it := range items {
		var c counter
		if err := tar.NewWriter(&c).WriteHeader(it.h); err != nil {
			return 0, fmt.Errorf("%s: %w", it.h.Name, err)
		}
		total += c.n + (it.h.Size+511)/512*512
	}
	return total + 1024, nil
}

// entrypoint is Apptainer's action, if the image has it and a shell to run
// it.
func (p *plan) entrypoint() []string {
	if p.has[execAction[1:]] && (p.has["bin/sh"] || p.has["usr/bin/sh"]) {
		return []string{execAction}
	}
	return nil
}

// Write writes a .sif image as an archive that "docker load" reads: one
// layer with its files, and a configuration whose entrypoint is Apptainer's
// action. Device nodes and sockets are left out, and setuid and setgid bits
// cleared.
func Write(w io.Writer, r io.ReaderAt, size int64, img Image, opts Options) (Result, error) {
	part, err := FindPartition(r, size)
	if err != nil {
		return Result{}, err
	}
	fs, err := squashfs.Open(io.NewSectionReader(r, part.Offset, part.Size), part.Size)
	if err != nil {
		return Result{}, err
	}
	p, err := walk(fs)
	if err != nil {
		return Result{}, err
	}
	items := p.items()
	n, err := layerSize(items)
	if err != nil {
		return Result{}, err
	}
	if opts.Room != nil {
		if err := opts.Room(n); err != nil {
			return Result{}, err
		}
	}
	res := Result{LayerSize: n, Files: len(items), Dropped: p.dropped, Arch: part.Arch}
	if res.Arch == "" {
		res.Arch = opts.Arch
	}
	if res.Arch == "" {
		res.Arch = runtime.GOARCH
	}
	created := time.Unix(max(part.Created, 0), 0).UTC()
	outer := tar.NewWriter(w)
	if err := outer.WriteHeader(&tar.Header{Name: "layer.tar", Typeflag: tar.TypeReg, Mode: 0o644, Size: n, ModTime: created}); err != nil {
		return Result{}, err
	}
	sum := sha256.New()
	inner := tar.NewWriter(io.MultiWriter(outer, sum))
	var punch *puncher
	if opts.Punch != nil {
		punch = newPuncher(p.files, part.Offset, opts.Punch)
		if opts.page > 0 {
			punch.page = opts.page
		}
	}
	if err := writeLayer(inner, fs, items, opts.Workers, punch); err != nil {
		return Result{}, err
	}
	if err := inner.Close(); err != nil {
		return Result{}, err
	}
	if punch != nil {
		res.Punched = punch.punched
	}
	res.DiffID = "sha256:" + hex.EncodeToString(sum.Sum(nil))
	config, err := json.Marshal(imageConfig{
		Architecture: res.Arch, OS: "linux", Created: created,
		Config:  containerConfig{Entrypoint: p.entrypoint(), Env: []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}, Labels: img.Labels},
		RootFS:  rootFS{Type: "layers", DiffIDs: []string{res.DiffID}},
		History: []history{{Created: created, CreatedBy: "htc-ep: converted from a .sif image"}},
	})
	if err != nil {
		return Result{}, err
	}
	manifest, err := json.Marshal([]archiveManifest{{Config: "config.json", RepoTags: img.Tags, Layers: []string{"layer.tar"}}})
	if err != nil {
		return Result{}, err
	}
	for _, f := range []struct {
		name string
		data []byte
	}{{"config.json", config}, {"manifest.json", manifest}} {
		if err := outer.WriteHeader(&tar.Header{Name: f.name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(f.data)), ModTime: created}); err != nil {
			return Result{}, err
		}
		if _, err := outer.Write(f.data); err != nil {
			return Result{}, err
		}
	}
	return res, outer.Close()
}

type imageConfig struct {
	Architecture string          `json:"architecture"`
	OS           string          `json:"os"`
	Created      time.Time       `json:"created"`
	Config       containerConfig `json:"config"`
	RootFS       rootFS          `json:"rootfs"`
	History      []history       `json:"history"`
}

type containerConfig struct {
	Entrypoint []string          `json:"Entrypoint,omitempty"`
	Env        []string          `json:"Env,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
}

type rootFS struct {
	Type    string   `json:"type"`
	DiffIDs []string `json:"diff_ids"`
}

type history struct {
	Created   time.Time `json:"created"`
	CreatedBy string    `json:"created_by"`
}

type archiveManifest struct {
	Config   string
	RepoTags []string
	Layers   []string
}

// piece is a part of a file's data: a block, or its tail in a fragment.
type piece struct {
	blk     squashfs.Block
	n       int
	frag    bool
	fragOff uint32
}

func pieces(in squashfs.Inode, bs uint32) []piece {
	out := make([]piece, 0, len(in.Blocks)+1)
	for i, b := range in.Blocks {
		out = append(out, piece{blk: b, n: int(min(uint64(bs), in.Size-uint64(i)*uint64(bs)))}) //nolint:gosec // at most a block
	}
	if in.Fragment != nil {
		out = append(out, piece{blk: *in.Fragment, n: int(in.Size % uint64(bs)), frag: true, fragOff: in.FragOff}) //nolint:gosec // less than a block
	}
	return out
}

// fragments keeps each fragment block, decompressed, while files that use
// it are still to be written.
type fragments struct {
	mu   sync.Mutex
	byAt map[int64]*fragment
}

type fragment struct {
	once sync.Once
	data []byte
	err  error
	left int
}

func (f *fragments) get(fs *squashfs.Reader, b squashfs.Block) ([]byte, error) {
	f.mu.Lock()
	fr := f.byAt[b.Offset]
	f.mu.Unlock()
	fr.once.Do(func() { fr.data, fr.err = fs.ReadFragment(b) })
	return fr.data, fr.err
}

// done is called once a piece from a fragment has been written.
func (f *fragments) done(b squashfs.Block) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fr := f.byAt[b.Offset]; fr != nil {
		if fr.left--; fr.left == 0 {
			delete(f.byAt, b.Offset)
		}
	}
}

type decoded struct {
	data []byte
	err  error
}

// writeLayer writes the headers, and the files' data, decompressed by
// several workers ahead of the writer.
func writeLayer(tw *tar.Writer, fs *squashfs.Reader, items []item, workers int, punch *puncher) error {
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	bs := fs.BlockSize()
	frags := &fragments{byAt: map[int64]*fragment{}}
	var all []piece
	for _, it := range items {
		if it.file != nil {
			for _, pc := range pieces(it.file.in, bs) {
				if pc.frag {
					fr := frags.byAt[pc.blk.Offset]
					if fr == nil {
						fr = &fragment{}
						frags.byAt[pc.blk.Offset] = fr
					}
					fr.left++
				}
				all = append(all, pc)
			}
		}
	}
	decode := func(pc piece) (d decoded) {
		defer func() {
			if r := recover(); r != nil {
				d = decoded{err: fmt.Errorf("%w: %v", squashfs.ErrFormat, r)}
			}
		}()
		if !pc.frag {
			buf := make([]byte, pc.n)
			return decoded{buf, fs.ReadBlock(pc.blk, buf)}
		}
		data, err := frags.get(fs, pc.blk)
		if err != nil {
			return decoded{err: err}
		}
		end := int(pc.fragOff) + pc.n
		if end > len(data) {
			return decoded{err: fmt.Errorf("%w: a file's end is past its fragment", squashfs.ErrFormat)}
		}
		return decoded{data: data[pc.fragOff:end]}
	}
	queue := make(chan chan decoded, 2*workers+8)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer close(queue)
		sem := make(chan struct{}, workers)
		for _, pc := range all {
			out := make(chan decoded, 1)
			select {
			case queue <- out:
			case <-stop:
				return
			}
			select {
			case sem <- struct{}{}:
			case <-stop:
				return
			}
			go func() {
				defer func() { <-sem }()
				out <- decode(pc)
			}()
		}
	}()
	for _, it := range items {
		if err := tw.WriteHeader(it.h); err != nil {
			return fmt.Errorf("%s: %w", it.h.Name, err)
		}
		if it.file == nil {
			continue
		}
		for _, pc := range pieces(it.file.in, bs) {
			d := <-<-queue
			if d.err != nil {
				return fmt.Errorf("%s: %w", it.h.Name, d.err)
			}
			if _, err := tw.Write(d.data); err != nil {
				return err
			}
			if pc.frag {
				frags.done(pc.blk)
			}
			if punch != nil && !pc.blk.Sparse {
				if err := punch.release(pc.blk); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// puncher gives up each block of the file once every file that uses it has
// been written: squashfs shares blocks between files with the same content,
// and the tails of small files share fragment blocks.
type puncher struct {
	base    int64 // where the file system starts in the file
	punch   func(offset, length int64) error
	starts  []int64
	ends    []int64
	refs    []int
	parent  []int
	lo, hi  []int64 // the run of given-up blocks that each root heads
	page    int64   // what the file system frees at a time
	punched int64
}

func newPuncher(files []*entry, base int64, punch func(offset, length int64) error) *puncher {
	count := map[int64]int{}
	stored := map[int64]int64{}
	for _, f := range files {
		for _, pc := range pieces(f.in, 1<<20) {
			if !pc.blk.Sparse {
				count[pc.blk.Offset]++
				stored[pc.blk.Offset] = int64(pc.blk.Stored)
			}
		}
	}
	p := &puncher{base: base, punch: punch, page: 4096}
	for at := range count {
		p.starts = append(p.starts, at)
	}
	slices.Sort(p.starts)
	n := len(p.starts)
	p.ends, p.refs, p.parent, p.lo, p.hi = make([]int64, n), make([]int, n), make([]int, n), make([]int64, n), make([]int64, n)
	for i, at := range p.starts {
		p.ends[i], p.refs[i], p.parent[i] = at+stored[at], count[at], -1
	}
	return p
}

func (p *puncher) find(i int) int {
	for p.parent[i] != i {
		p.parent[i] = p.parent[p.parent[i]]
		i = p.parent[i]
	}
	return i
}

func (p *puncher) union(a, b int) {
	ra, rb := p.find(a), p.find(b)
	if ra == rb {
		return
	}
	p.parent[rb] = ra
	p.lo[ra], p.hi[ra] = min(p.lo[ra], p.lo[rb]), max(p.hi[ra], p.hi[rb])
}

// release counts one use of a block as done, and gives up the pages that are
// then wholly in blocks that nothing needs.
func (p *puncher) release(b squashfs.Block) error {
	i, ok := slices.BinarySearch(p.starts, b.Offset)
	if !ok {
		return errors.New("a block that was not counted")
	}
	if p.refs[i]--; p.refs[i] > 0 {
		return nil
	}
	p.parent[i], p.lo[i], p.hi[i] = i, p.starts[i], p.ends[i]
	if i > 0 && p.parent[i-1] >= 0 && p.ends[i-1] == p.starts[i] {
		p.union(i-1, i)
	}
	if i+1 < len(p.starts) && p.parent[i+1] >= 0 && p.ends[i] == p.starts[i+1] {
		p.union(i, i+1)
	}
	r := p.find(i)
	lo, hi := p.base+p.lo[r], p.base+p.hi[r]
	from := (p.base + p.starts[i]) / p.page * p.page
	if from < lo {
		from += p.page
	}
	to := (p.base + p.ends[i] + p.page - 1) / p.page * p.page
	if to > hi {
		to -= p.page
	}
	if from >= to {
		return nil
	}
	p.punched += to - from
	return p.punch(from, to-from)
}
