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
	"archive/tar"
	"cmp"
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
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/sif2oci/sif"
	"github.com/htcondor/htc-fleet/sif2oci/squashfs"
)

// Apptainer's action for "apptainer exec": it sources the image's
// /.singularity.d/env/*.sh and runs its arguments, so the converted image
// runs a command as "apptainer exec IMAGE COMMAND" does.
const execAction = "/.singularity.d/actions/exec"

// The conversion's own entrypoint, which adds the job's user and group to
// /etc/passwd and /etc/group, as Apptainer gives them, and then runs
// Apptainer's action. Docker runs the job as a number that the image does
// not name; the files are made writable in the layer, so that each
// container adds its own.
const (
	startDir    = ".singularity.d/sif2oci"
	startScript = "/" + startDir + "/start"
)

// startText is startScript. It needs nothing but a POSIX shell. The name is
// the Owner in the HTCondor job ad that $_CONDOR_JOB_AD names, if there is
// one, or "job".
const startText = `#!/bin/sh
# sif2oci: the job's user and group in /etc/passwd and /etc/group, as
# Apptainer gives them; then the command, which is Apptainer's action.
u= g=
while read -r k a _; do
	case $k in
	Uid:) u=$a ;;
	Gid:) g=$a ;;
	esac
done </proc/self/status
n=job
if [ -n "${_CONDOR_JOB_AD:-}" ] && [ -r "$_CONDOR_JOB_AD" ]; then
	while IFS= read -r l; do
		case $l in
		'Owner = "'*'"')
			o=${l#'Owner = "'}
			o=${o%'"'}
			case $o in
			'' | *[!A-Za-z0-9._-]*) ;;
			*) n=$o ;;
			esac
			break
			;;
		esac
	done <"$_CONDOR_JOB_AD"
fi
# has: whether a file has a line whose third field is $2; end is set if
# its last line has no newline.
has() {
	r=1 end=
	while IFS= read -r l || { [ -n "$l" ] && end=1; }; do
		id=${l#*:}
		id=${id#*:}
		id=${id%%:*}
		[ "$id" = "$2" ] && r=0
		[ -n "$end" ] && break
	done <"$1"
	return $r
}
if [ -n "$u" ] && [ -w /etc/passwd ] && ! has /etc/passwd "$u"; then
	[ -n "$end" ] && echo >>/etc/passwd
	printf '%s:x:%s:%s:%s:%s:/bin/sh\n' "$n" "$u" "$g" "$n" "${HOME:-/}" >>/etc/passwd
fi
if [ -n "$g" ] && [ -w /etc/group ] && ! has /etc/group "$g"; then
	[ -n "$end" ] && echo >>/etc/group
	printf '%s:x:%s:\n' "$n" "$g" >>/etc/group
fi
exec "$@"
`

const (
	maxEntries = 1 << 22
	maxPath    = 4096
	maxDepth   = 512
)

// maxPathBytes is the most bytes of all paths together: a million paths of
// 128 bytes take half of it. Tests change it.
var maxPathBytes = 256 << 20

// The most blocks that the files of an image may list together: one for
// every blocksPerByte bytes of its file system, or fewBlocks. A block is
// listed in 4 bytes of the inode table, and kept in 16 bytes of memory; an
// image's data, decompressed and with the blocks that files share counted
// for each, is rarely more than a few times its size. Tests change
// fewBlocks.
const blocksPerByte = 64

var fewBlocks = 1 << 20

// Options are how an image is converted.
type Options struct {
	// Punch gives up bytes of the .sif file, from offset for length, once
	// nothing more will be read there; nil keeps them.
	Punch func(offset, length int64) error
	// Workers decompress blocks at the same time; 0 is one for each CPU.
	Workers int
	// Arch is the image's architecture if the .sif image does not say.
	Arch string
	// Room is told the least the layer's size can be, before the file
	// system is listed, and then its size, before anything is written; its
	// error stops the conversion.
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
	// PunchStopped is why bytes stopped being given up: the file system
	// does not do it.
	PunchStopped error
}

// entry is a path and what is there; links are a file's other names.
// names counts the names of an inode with more than one link.
type entry struct {
	path  string
	in    squashfs.Inode
	links []string
	names uint32
}

// plan is what goes into the layer, in order.
type plan struct {
	dirs, others, files []*entry
	dropped             int
	// seen are the types of the paths that the entrypoint needs or changes,
	// 0 for a file's second name; passwd and group are those files.
	seen          map[string]squashfs.Type
	passwd, group *entry
}

// watched are the paths that the entrypoint needs or changes.
var watched = map[string]bool{execAction[1:]: true, "bin/sh": true, "usr/bin/sh": true, "etc": true,
	".singularity.d": true, startDir: true, "etc/passwd": true, "etc/group": true}

// note records a path that the entrypoint needs or changes; e is nil for a
// file's second name.
func (p *plan) note(path string, e *entry, t squashfs.Type) {
	if !watched[path] {
		return
	}
	if p.seen == nil {
		p.seen = map[string]squashfs.Type{}
	}
	if e == nil {
		t = 0
	}
	p.seen[path] = t
	if t == squashfs.File && path == "etc/passwd" {
		p.passwd = e
	}
	if t == squashfs.File && path == "etc/group" {
		p.group = e
	}
}

func (p *plan) has(path string) bool {
	_, ok := p.seen[path]
	return ok
}

// walk lists the file system. A name that would leave the root, a loop of
// directories, an entry whose inode is of another type than its directory
// says, and blocks that partly overlap are errors. So are more inodes than
// the superblock gives, more names for an inode than its links, and more
// blocks than blocksPerByte and fewBlocks allow.
func walk(fs *squashfs.Reader) (*plan, error) {
	root, err := fs.Root()
	if err != nil {
		return nil, err
	}
	p := &plan{}
	links := map[uint64]*entry{} // inodes other than directories with more than one link
	seenDirs := map[uint64]bool{root.Ref: true}
	inodes, mostInodes := 1, int(fs.Inodes()) // the root is one
	blocks, mostBlocks := 0, max(fewBlocks, int(fs.Size()/blocksPerByte))
	type todo struct {
		dir    squashfs.Inode
		prefix string
		depth  int
	}
	stack := []todo{{root, "", 0}}
	count := 0
	pathBytes := 0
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
			if pathBytes += len(path); pathBytes > maxPathBytes {
				return nil, fmt.Errorf("the image's paths take more than %d MiB", maxPathBytes>>20)
			}
			whiteout := strings.HasPrefix(e.Name, ".wh.")
			if f, ok := links[e.Ref]; ok {
				if err := p.another(f, path, e.Type, whiteout); err != nil {
					return nil, err
				}
				continue
			}
			if inodes++; inodes > mostInodes {
				return nil, fmt.Errorf("%w: the file system lists more than the %d inodes its superblock gives", squashfs.ErrFormat, mostInodes)
			}
			if whiteout {
				p.dropped++
				continue
			}
			in, err := fs.Inode(e.Ref)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if in.Type != e.Type {
				return nil, fmt.Errorf("%s: %w: listed as a %s but is a %s", path, squashfs.ErrFormat, e.Type, in.Type)
			}
			var made *entry
			switch in.Type {
			case squashfs.Dir:
				if seenDirs[in.Ref] {
					return nil, fmt.Errorf("%s: %w: a directory is listed twice", path, squashfs.ErrFormat)
				}
				if t.depth+1 > maxDepth {
					return nil, fmt.Errorf("the image has directories deeper than %d", maxDepth)
				}
				seenDirs[in.Ref] = true
				made = &entry{path: path, in: in}
				p.dirs = append(p.dirs, made)
				stack = append(stack, todo{in, path + "/", t.depth + 1})
			case squashfs.File:
				if blocks += len(in.Blocks); blocks > mostBlocks {
					return nil, fmt.Errorf("the image's files list more than %d blocks", mostBlocks)
				}
				made = &entry{path: path, in: in}
				p.files = append(p.files, made)
			case squashfs.Symlink, squashfs.Fifo:
				made = &entry{path: path, in: in}
				p.others = append(p.others, made)
			default:
				p.dropped++
			}
			p.note(path, made, in.Type)
			if in.Type != squashfs.Dir && in.Nlink > 1 {
				if made == nil {
					made = &entry{path: path, in: in}
				}
				made.names = 1
				links[e.Ref] = made
			}
		}
	}
	if err := oneName(p); err != nil {
		return nil, err
	}
	if err := checkBlocks(p.files); err != nil {
		return nil, err
	}
	// Files in the order of their data, so that the image is read from the
	// start to the end.
	sort.SliceStable(p.files, func(i, j int) bool { return dataStart(p.files[i].in) < dataStart(p.files[j].in) })
	return p, nil
}

// another adds another name of an inode with more than one link: a hard
// link for a file, and the same inode again for a symbolic link or a FIFO.
// A whiteout is left out.
func (p *plan) another(e *entry, path string, listed squashfs.Type, whiteout bool) error {
	if listed != e.in.Type {
		return fmt.Errorf("%s: %w: listed as a %s but is a %s", path, squashfs.ErrFormat, listed, e.in.Type)
	}
	if e.names++; e.names > e.in.Nlink {
		return fmt.Errorf("%s: %w: inode %d has %d links and more names", path, squashfs.ErrFormat, e.in.Number, e.in.Nlink)
	}
	switch {
	case whiteout:
		p.dropped++
	case e.in.Type == squashfs.File:
		e.links = append(e.links, path)
		p.note(path, nil, squashfs.File)
	case e.in.Type == squashfs.Symlink || e.in.Type == squashfs.Fifo:
		made := &entry{path: path, in: e.in}
		p.others = append(p.others, made)
		p.note(path, made, e.in.Type)
	default:
		p.dropped++
		p.note(path, nil, e.in.Type)
	}
	return nil
}

// oneName refuses an inode of one link that more than one name has.
func oneName(p *plan) error {
	var refs []uint64
	for _, list := range [][]*entry{p.files, p.others} {
		for _, e := range list {
			if e.in.Nlink <= 1 {
				refs = append(refs, e.in.Ref)
			}
		}
	}
	slices.Sort(refs)
	for i := 1; i < len(refs); i++ {
		if refs[i] == refs[i-1] {
			return fmt.Errorf("%w: an inode of one link has more than one name", squashfs.ErrFormat)
		}
	}
	return nil
}

// checkBlocks refuses files whose stored blocks partly overlap: a block is
// either where another is, of the same size, as mksquashfs shares the
// blocks of files with the same content, or apart from every other.
func checkBlocks(files []*entry) error {
	type run struct {
		at int64
		n  uint32
	}
	var runs []run
	for _, f := range files {
		for _, b := range f.in.Blocks {
			if !b.Sparse {
				runs = append(runs, run{b.Offset, b.Stored})
			}
		}
		if f.in.Fragment != nil {
			runs = append(runs, run{f.in.Fragment.Offset, f.in.Fragment.Stored})
		}
	}
	slices.SortFunc(runs, func(a, b run) int {
		if a.at != b.at {
			return cmp.Compare(a.at, b.at)
		}
		return cmp.Compare(a.n, b.n)
	})
	for i := 1; i < len(runs); i++ {
		a, b := runs[i-1], runs[i]
		if a == b {
			continue
		}
		if a.at == b.at || a.at+int64(a.n) > b.at {
			return fmt.Errorf("%w: blocks at %d and %d overlap", squashfs.ErrFormat, a.at, b.at)
		}
	}
	return nil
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

// item is an entry of the layer: one of the file system's, a second name of
// a file, or one that the conversion adds. Its header is made when it is
// needed.
type item struct {
	e        *entry
	link     string // a second name of e, a file
	data     []byte // what an added file has
	added    *tar.Header
	writable bool // a file whose mode becomes 0666
}

func (it item) header() *tar.Header {
	switch {
	case it.added != nil:
		return it.added
	case it.link != "":
		h := header(it.link, it.e.in)
		h.Typeflag, h.Size, h.Linkname = tar.TypeLink, 0, it.e.path
		return h
	}
	h := header(it.e.path, it.e.in)
	if it.writable {
		h.Mode = 0o666
	}
	return h
}

// file is the file whose data follows the item's header, if any.
func (it item) file() *entry {
	if it.added == nil && it.link == "" && it.e.in.Type == squashfs.File {
		return it.e
	}
	return nil
}

func (p *plan) items() []item {
	out := make([]item, 0, len(p.dirs)+len(p.others)+len(p.files)+4)
	start := p.start()
	for _, d := range p.dirs {
		out = append(out, item{e: d})
	}
	if start && !p.has("etc") {
		out = append(out, added(&tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o755}, nil))
	}
	if start {
		out = append(out, added(&tar.Header{Name: startDir + "/", Typeflag: tar.TypeDir, Mode: 0o755}, nil))
	}
	for _, o := range p.others {
		out = append(out, item{e: o})
	}
	for _, f := range p.files {
		out = append(out, item{e: f, writable: start && (f == p.passwd || f == p.group)})
		for _, l := range f.links {
			out = append(out, item{e: f, link: l})
		}
	}
	if start {
		etc, ok := p.seen["etc"]
		for _, name := range []string{"etc/passwd", "etc/group"} {
			if (!ok || etc == squashfs.Dir) && !p.has(name) {
				out = append(out, added(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o666}, nil))
			}
		}
		out = append(out, added(&tar.Header{Name: startScript[1:], Typeflag: tar.TypeReg, Mode: 0o755}, []byte(startText)))
	}
	return out
}

// added is an item that the conversion adds.
func added(h *tar.Header, data []byte) item {
	h.Size = int64(len(data))
	h.ModTime = time.Unix(0, 0)
	return item{added: h, data: data}
}

type counter struct{ n int64 }

func (c *counter) Write(b []byte) (int, error) { c.n += int64(len(b)); return len(b), nil }

// layerSize is how long the layer's tar archive will be.
func layerSize(items []item) (int64, error) {
	var total int64
	var c counter
	tw := tar.NewWriter(&c)
	for _, it := range items {
		h := it.header()
		data := h.Size
		// Below 8 GiB, a size changes nothing in a header but its digits.
		w, counted := tw, *h
		if data < 1<<33 {
			counted.Size = 0
		} else {
			w = tar.NewWriter(&c)
		}
		before := c.n
		if err := w.WriteHeader(&counted); err != nil {
			return 0, fmt.Errorf("%s: %w", h.Name, err)
		}
		if err := w.Flush(); err != nil {
			return 0, err
		}
		total += c.n - before + (data+511)/512*512
	}
	return total + 1024, nil
}

// start is whether the image starts through startScript: it has Apptainer's
// action, a shell, and nothing where the script goes.
func (p *plan) start() bool {
	return p.action() && p.seen[".singularity.d"] == squashfs.Dir && !p.has(startDir)
}

// action is whether the image has Apptainer's action and a shell to run it.
func (p *plan) action() bool {
	return p.has(execAction[1:]) && (p.has("bin/sh") || p.has("usr/bin/sh"))
}

// entrypoint is Apptainer's action, through startScript, if the image has
// the action and a shell to run it.
func (p *plan) entrypoint() []string {
	switch {
	case p.start():
		return []string{startScript, execAction}
	case p.action():
		return []string{execAction}
	}
	return nil
}

// Write writes a .sif image as an archive that "docker load" reads: one
// layer with its files, and a configuration whose entrypoint is Apptainer's
// action. Device nodes and sockets are left out, and setuid and setgid bits
// cleared. An image with Apptainer's action and a shell starts through a
// script that adds the container's user and group to /etc/passwd and
// /etc/group, which the layer makes writable, and then runs the action.
func Write(w io.Writer, r io.ReaderAt, size int64, img Image, opts Options) (Result, error) {
	part, err := sif.FindPartition(r, size)
	if err != nil {
		return Result{}, err
	}
	fs, err := squashfs.Open(io.NewSectionReader(r, part.Offset, part.Size), part.Size)
	if err != nil {
		return Result{}, err
	}
	// The layer holds at least the data, decompressed.
	if opts.Room != nil {
		if err := opts.Room(fs.DataEnd()); err != nil {
			return Result{}, err
		}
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
		res.Punched, res.PunchStopped = punch.punched, punch.stopped
	}
	res.DiffID = "sha256:" + hex.EncodeToString(sum.Sum(nil))
	config, err := json.Marshal(imageConfig{
		Architecture: res.Arch, OS: "linux", Created: created,
		Config:  containerConfig{Entrypoint: p.entrypoint(), Env: []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}, Labels: img.Labels},
		RootFS:  rootFS{Type: "layers", DiffIDs: []string{res.DiffID}},
		History: []history{{Created: created, CreatedBy: "sif2oci: converted from a .sif image"}},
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

// maxResident is the most fragment blocks that are kept decompressed at
// once; one that is needed again after it was dropped is read again. Tests
// change it.
var maxResident = 64

// fragments keeps fragment blocks, decompressed, while files that use them
// are still to be written.
type fragments struct {
	mu       sync.Mutex
	byAt     map[int64]*fragment
	resident []int64 // where the kept ones are, the oldest first
}

type fragment struct {
	data    []byte
	err     error
	loading chan struct{} // closed when the read under way ends
	left    int
}

func (f *fragments) get(fs *squashfs.Reader, b squashfs.Block) ([]byte, error) {
	for {
		f.mu.Lock()
		fr := f.byAt[b.Offset]
		switch {
		case fr == nil:
			f.mu.Unlock()
			return nil, errors.New("a fragment that was not counted")
		case fr.data != nil || fr.err != nil:
			data, err := fr.data, fr.err
			f.mu.Unlock()
			return data, err
		case fr.loading != nil:
			wait := fr.loading
			f.mu.Unlock()
			<-wait
			continue
		}
		done := make(chan struct{})
		fr.loading = done
		f.mu.Unlock()
		data, err := fs.ReadFragment(b)
		f.mu.Lock()
		fr.loading = nil
		fr.data, fr.err = data, err
		if err == nil {
			f.keep(b.Offset)
		}
		close(done)
		f.mu.Unlock()
		return data, err
	}
}

// keep counts a fragment as kept, and drops the oldest beyond maxResident.
func (f *fragments) keep(at int64) {
	f.resident = append(f.resident, at)
	for len(f.resident) > maxResident {
		if old := f.byAt[f.resident[0]]; old != nil {
			old.data = nil
		}
		f.resident = f.resident[1:]
	}
}

// done is called once a piece from a fragment has been written.
func (f *fragments) done(b squashfs.Block) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fr := f.byAt[b.Offset]; fr != nil {
		if fr.left--; fr.left == 0 {
			delete(f.byAt, b.Offset)
			if i := slices.Index(f.resident, b.Offset); i >= 0 {
				f.resident = slices.Delete(f.resident, i, i+1)
			}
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
		if f := it.file(); f != nil {
			for _, pc := range pieces(f.in, bs) {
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
		h := it.header()
		if err := tw.WriteHeader(h); err != nil {
			return fmt.Errorf("%s: %w", h.Name, err)
		}
		if it.data != nil {
			if _, err := tw.Write(it.data); err != nil {
				return err
			}
		}
		f := it.file()
		if f == nil {
			continue
		}
		for _, pc := range pieces(f.in, bs) {
			d := <-<-queue
			if d.err != nil {
				return fmt.Errorf("%s: %w", h.Name, d.err)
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
	stopped error // why nothing more is given up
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
	if from >= to || p.stopped != nil {
		return nil
	}
	if err := p.punch(from, to-from); err != nil {
		if !unsupported(err) {
			return err
		}
		// The conversion goes on, keeping the file whole.
		p.stopped = err
		return nil
	}
	p.punched += to - from
	return nil
}

// unsupported is whether an error says that a file system cannot give up a
// file's bytes.
func unsupported(err error) bool {
	return errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EINVAL)
}
