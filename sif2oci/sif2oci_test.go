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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/htcondor/htc-fleet/sif2oci/internal/siftest"
	"github.com/htcondor/htc-fleet/sif2oci/sif"
	"github.com/htcondor/htc-fleet/sif2oci/squashfs"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("squashfs", "testdata", name)) //nolint:gosec // the tests' own files
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type layerEntry struct {
	h    *tar.Header
	data []byte
}

// unpack reads the archive that Write wrote.
func unpack(t *testing.T, archive []byte) (layer []layerEntry, config imageConfig, manifest []archiveManifest, diffID string) {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(archive))
	var names []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		switch h.Name {
		case "layer.tar":
			sum := sha256.Sum256(data)
			diffID = "sha256:" + hex.EncodeToString(sum[:])
			lr := tar.NewReader(bytes.NewReader(data))
			for {
				lh, err := lr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				ld, err := io.ReadAll(lr)
				if err != nil {
					t.Fatal(err)
				}
				layer = append(layer, layerEntry{lh, ld})
			}
		case "config.json":
			if err := json.Unmarshal(data, &config); err != nil {
				t.Fatal(err)
			}
		case "manifest.json":
			if err := json.Unmarshal(data, &manifest); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !slices.Equal(names, []string{"layer.tar", "config.json", "manifest.json"}) {
		t.Errorf("the archive has %v", names)
	}
	return layer, config, manifest, diffID
}

func convert(t *testing.T, image []byte, opts Options) ([]byte, Result) {
	t.Helper()
	var out bytes.Buffer
	res, err := Write(&out, bytes.NewReader(image), int64(len(image)), Image{Tags: []string{"example.org/image:1"}, Labels: map[string]string{"k": "v"}}, opts)
	if err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), res
}

// TestLayer: the layer has what the file system has, in a form Docker
// applies: directories first, a file's second name as a hard link, no
// device node, no setuid bit.
func TestLayer(t *testing.T) {
	for _, name := range []string{"gzip.sqfs", "zstd.sqfs"} {
		t.Run(name, func(t *testing.T) {
			image := siftest.Wrap(fixture(t, name), siftest.Squash, "02")
			archive, res := convert(t, image, Options{Workers: 3})
			layer, config, manifest, diffID := unpack(t, archive)
			if diffID != res.DiffID || !slices.Equal(config.RootFS.DiffIDs, []string{diffID}) {
				t.Errorf("diff id %s, config %v, result %s", diffID, config.RootFS.DiffIDs, res.DiffID)
			}
			if config.Architecture != "amd64" || config.OS != "linux" || config.Config.Labels["k"] != "v" {
				t.Errorf("config %+v", config)
			}
			if len(config.Config.Entrypoint) != 0 {
				t.Errorf("an entrypoint without Apptainer's action: %v", config.Config.Entrypoint)
			}
			if len(manifest) != 1 || manifest[0].Config != "config.json" || !slices.Equal(manifest[0].Layers, []string{"layer.tar"}) || len(manifest[0].RepoTags) != 1 {
				t.Errorf("manifest %+v", manifest)
			}
			byName := map[string]layerEntry{}
			lastDir := -1
			firstOther := len(layer)
			for i, e := range layer {
				byName[strings.TrimSuffix(e.h.Name, "/")] = e
				if e.h.Typeflag == tar.TypeDir {
					lastDir = i
				} else {
					firstOther = min(firstOther, i)
				}
				if strings.HasPrefix(e.h.Name, "/") || strings.Contains(e.h.Name, "..") {
					t.Errorf("entry %q", e.h.Name)
				}
			}
			if lastDir > firstOther {
				t.Error("a directory comes after a file")
			}
			checkEntries(t, byName, res)
			// The same image, converted again, is the same layer.
			again, _ := convert(t, image, Options{Workers: 1})
			if !bytes.Equal(again, archive) {
				t.Error("two conversions differ")
			}
		})
	}
}

// checkEntries checks the layer's entries against what make.sh wrote.
func checkEntries(t *testing.T, byName map[string]layerEntry, res Result) {
	t.Helper()
	if _, ok := byName["a/null"]; ok {
		t.Error("the device node is in the layer")
	}
	if res.Dropped != 1 {
		t.Errorf("%d dropped", res.Dropped)
	}
	if e := byName["a/hello-link"]; e.h.Typeflag != tar.TypeLink || e.h.Linkname != "a/hello" {
		if e2 := byName["a/hello"]; e2.h.Typeflag != tar.TypeLink || e2.h.Linkname != "a/hello-link" {
			t.Errorf("no hard link: %+v %+v", e.h, e2.h)
		}
	}
	if e := byName["a/suid"]; e.h.Mode != 0o755 {
		t.Errorf("a/suid has mode %o", e.h.Mode)
	}
	if e := byName["a/owned"]; e.h.Uid != 1234 || e.h.Gid != 5678 {
		t.Errorf("a/owned is %d:%d", e.h.Uid, e.h.Gid)
	}
	if e := byName["a/b/c"]; e.h.Mode != 0o700 {
		t.Errorf("a/b/c has mode %o", e.h.Mode)
	}
	if e := byName["a/b/to-hello"]; e.h.Typeflag != tar.TypeSymlink || e.h.Linkname != "../hello" {
		t.Errorf("a/b/to-hello: %+v", e.h)
	}
	if e := byName["a/fifo"]; e.h.Typeflag != tar.TypeFifo {
		t.Errorf("a/fifo: %+v", e.h)
	}
	want := map[string]string{
		"a/b/big":     "e4ee97ec252749d2096447e849628d0d7734f51700416eefbb33574bf0b3ee75",
		"a/random":    "2d1c562250cb6b654dd7bc7a01aeeebe0d51d756eee61b650db4ea958f8b497c",
		"a/sparse":    "f3cc103136423a57975750907ebc1d367e2985ac6338976d4d5a439f50323f4a",
		"a/b/c/small": "aca1ec264385be9e85f4c46baa002e681b8fcde99fd1a6c97d3412ce380b81be",
	}
	for path, sum := range want {
		s := sha256.Sum256(byName[path].data)
		if hex.EncodeToString(s[:]) != sum {
			t.Errorf("%s has other content", path)
		}
	}
}

// TestApptainerEntrypoint: with Apptainer's action and a shell, the image
// starts the job through the start script and the action; without a place
// for the script, through the action alone; without a shell, not at all.
func TestApptainerEntrypoint(t *testing.T) {
	p := &plan{}
	p.note(".singularity.d", &entry{}, squashfs.Dir)
	p.note(execAction[1:], &entry{}, squashfs.File)
	p.note("usr/bin/sh", &entry{}, squashfs.File)
	if !slices.Equal(p.entrypoint(), []string{startScript, execAction}) {
		t.Error(p.entrypoint())
	}
	p.note(startDir, &entry{}, squashfs.File)
	if !slices.Equal(p.entrypoint(), []string{execAction}) {
		t.Error(p.entrypoint())
	}
	delete(p.seen, "usr/bin/sh")
	if p.entrypoint() != nil {
		t.Error("an entrypoint without a shell")
	}
}

// TestEncrypted: an encrypted image is refused by name.
func TestEncrypted(t *testing.T) {
	enc := siftest.Wrap(fixture(t, "gzip.sqfs"), siftest.EncryptedSquash, "04")
	var out bytes.Buffer
	if _, err := Write(&out, bytes.NewReader(enc), int64(len(enc)), Image{}, Options{}); !errors.Is(err, sif.ErrEncrypted) {
		t.Errorf("converting an encrypted image: %v", err)
	}
}

// zeroing is an image in memory whose punched bytes become zeros, so that
// reading a byte after it was given up shows.
type zeroing struct {
	mu   sync.Mutex
	data []byte
	got  [][2]int64
}

func (z *zeroing) ReadAt(b []byte, off int64) (int, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	return bytes.NewReader(z.data).ReadAt(b, off)
}

func (z *zeroing) punch(off, n int64) error {
	z.mu.Lock()
	defer z.mu.Unlock()
	for _, g := range z.got {
		if off < g[0]+g[1] && g[0] < off+n {
			return errors.New("a range given up twice")
		}
	}
	z.got = append(z.got, [2]int64{off, n})
	clear(z.data[off : off+n])
	return nil
}

// TestPunch: every block is given up once, after the last file that uses it
// is written, so the layer is the same as without punching; with pages of
// one byte, that is every byte of every stored block.
func TestPunch(t *testing.T) {
	for _, name := range []string{"gzip.sqfs", "zstd.sqfs", "plain.sqfs"} {
		image := siftest.Wrap(fixture(t, name), siftest.Squash, "02")
		want, _ := convert(t, image, Options{})
		for _, pg := range []int64{1, 512, 4096} {
			z := &zeroing{data: bytes.Clone(image)}
			var out bytes.Buffer
			res, err := Write(&out, z, int64(len(image)), Image{Tags: []string{"example.org/image:1"}, Labels: map[string]string{"k": "v"}}, Options{Punch: z.punch, Workers: 4, page: pg})
			if err != nil {
				t.Fatalf("%s, pages of %d: %v", name, pg, err)
			}
			if !bytes.Equal(out.Bytes(), want) {
				t.Errorf("%s, pages of %d: punching changed the layer", name, pg)
			}
			if pg == 1 {
				fs := mustOpen(t, image)
				p, err := walk(fs)
				if err != nil {
					t.Fatal(err)
				}
				stored := map[int64]int64{}
				for _, f := range p.files {
					for _, pc := range pieces(f.in, fs.BlockSize()) {
						stored[pc.blk.Offset] = int64(pc.blk.Stored)
					}
				}
				var total int64
				for _, n := range stored {
					total += n
				}
				if res.Punched != total {
					t.Errorf("%s: %d bytes given up of %d", name, res.Punched, total)
				}
			}
		}
	}
}

func mustOpen(t *testing.T, image []byte) *squashfs.Reader {
	t.Helper()
	part, err := sif.FindPartition(bytes.NewReader(image), int64(len(image)))
	if err != nil {
		t.Fatal(err)
	}
	fs, err := squashfs.Open(io.NewSectionReader(bytes.NewReader(image), part.Offset, part.Size), part.Size)
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

// TestRoom: the least the layer can be is known before the file system is
// listed, and its size before anything is written; a disk without room
// stops the conversion at either.
func TestRoom(t *testing.T) {
	image := siftest.Wrap(fixture(t, "gzip.sqfs"), siftest.Squash, "02")
	for refuse := range 3 {
		var told []int64
		var out bytes.Buffer
		res, err := Write(&out, bytes.NewReader(image), int64(len(image)), Image{}, Options{Room: func(n int64) error {
			told = append(told, n)
			if len(told) == refuse {
				return ErrNoRoom
			}
			return nil
		}})
		switch {
		case refuse > 0 && (!errors.Is(err, ErrNoRoom) || out.Len() != 0 || len(told) != refuse):
			t.Errorf("refused at call %d: %v, %d bytes written, told %v", refuse, err, out.Len(), told)
		case refuse == 0 && (err != nil || len(told) != 2 || told[0] <= 0 || told[0] > told[1] || res.LayerSize != told[1]):
			t.Errorf("%v, told %v, layer %d", err, told, res.LayerSize)
		}
	}
	if _, err := Write(io.Discard, bytes.NewReader(image), int64(len(image)), Image{}, Options{Room: Room(t.TempDir())}); err != nil {
		t.Error(err)
	}
}

// TestPathBytes: an image whose paths take more than maxPathBytes is
// refused while it is listed.
func TestPathBytes(t *testing.T) {
	fs := mustOpen(t, fixture(t, "gzip.sqfs"))
	defer func(n int) { maxPathBytes = n }(maxPathBytes)
	maxPathBytes = 100
	if _, err := walk(fs); err == nil || !strings.Contains(err.Error(), "paths take more than") {
		t.Errorf("%v", err)
	}
}

// TestOverlappingBlocks: files may share whole blocks, as mksquashfs shares
// those of files with the same content, but not parts of blocks.
func TestOverlappingBlocks(t *testing.T) {
	file := func(blocks ...squashfs.Block) *entry {
		return &entry{in: squashfs.Inode{Type: squashfs.File, Blocks: blocks}}
	}
	b := func(at int64, n uint32) squashfs.Block { return squashfs.Block{Offset: at, Stored: n} }
	frag := b(500, 50)
	withFrag := file(b(100, 100))
	withFrag.in.Fragment = &frag
	for _, c := range []struct {
		name  string
		files []*entry
		ok    bool
	}{
		{"apart", []*entry{file(b(100, 100), b(200, 100)), file(b(300, 10))}, true},
		{"shared", []*entry{file(b(100, 100), b(200, 100)), file(b(100, 100), b(200, 100)), file(b(200, 100))}, true},
		{"sparse", []*entry{file(b(100, 100), squashfs.Block{Sparse: true}), file(squashfs.Block{Sparse: true})}, true},
		{"fragment", []*entry{withFrag, withFrag, file(b(400, 100))}, true},
		{"into the next", []*entry{file(b(100, 100)), file(b(150, 100))}, false},
		{"same start, other size", []*entry{file(b(100, 100)), file(b(100, 50))}, false},
		{"into a fragment", []*entry{withFrag, file(b(520, 10))}, false},
	} {
		if err := checkBlocks(c.files); (err == nil) != c.ok || err != nil && !errors.Is(err, squashfs.ErrFormat) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// TestFewFragmentsKept: with one fragment block kept at a time, the layer is
// the same.
func TestFewFragmentsKept(t *testing.T) {
	image := siftest.Wrap(fixture(t, "gzip.sqfs"), siftest.Squash, "02")
	want, _ := convert(t, image, Options{Workers: 4})
	defer func(n int) { maxResident = n }(maxResident)
	maxResident = 1
	got, _ := convert(t, image, Options{Workers: 4})
	if !bytes.Equal(got, want) {
		t.Error("the layer differs")
	}
	f := &fragments{byAt: map[int64]*fragment{1: {data: []byte("a"), left: 1}, 2: {data: []byte("b"), left: 1}}}
	f.keep(1)
	f.keep(2)
	if f.byAt[1].data != nil || f.byAt[2].data == nil || len(f.resident) != 1 {
		t.Errorf("kept %v", f.resident)
	}
}

// TestPunchUnsupported: a file system that cannot give up a file's blocks
// leaves the file whole and the conversion goes on; another error stops it.
func TestPunchUnsupported(t *testing.T) {
	image := siftest.Wrap(fixture(t, "gzip.sqfs"), siftest.Squash, "02")
	want, _ := convert(t, image, Options{})
	for _, e := range []error{syscall.EOPNOTSUPP, syscall.EINVAL, errors.ErrUnsupported, syscall.EIO} {
		calls := 0
		var out bytes.Buffer
		res, err := Write(&out, bytes.NewReader(image), int64(len(image)), Image{Tags: []string{"example.org/image:1"}, Labels: map[string]string{"k": "v"}},
			Options{Punch: func(int64, int64) error { calls++; return e }, page: 1})
		if errors.Is(e, syscall.EIO) {
			if !errors.Is(err, syscall.EIO) {
				t.Errorf("EIO: %v", err)
			}
			continue
		}
		if err != nil || !bytes.Equal(out.Bytes(), want) || !errors.Is(res.PunchStopped, e) || res.Punched != 0 || calls != 1 {
			t.Errorf("%v: %v, stopped %v, %d punched, %d calls", e, err, res.PunchStopped, res.Punched, calls)
		}
	}
}

// TestDamagedImage: a damaged image is an error, never a panic or a layer
// that claims to be whole: what is written without an error is an archive
// whose layer has the diff id its configuration names, every entry of it
// whole.
func TestDamagedImage(t *testing.T) {
	for _, name := range []string{"gzip.sqfs", "apptainer.sqfs"} {
		image := siftest.Wrap(fixture(t, name), siftest.Squash, "02")
		whole := 0
		for i := 0; i < len(image); i += 13 {
			d := bytes.Clone(image)
			d[i] ^= 0x5a
			var out bytes.Buffer
			res, err := Write(&out, bytes.NewReader(d), int64(len(d)), Image{}, Options{Workers: 2})
			if err != nil {
				continue
			}
			whole++
			if why := claimsWhole(out.Bytes(), res); why != "" {
				t.Errorf("%s, byte %d changed: %s", name, i, why)
			}
		}
		if whole == 0 {
			t.Errorf("%s: no change left a convertible image", name)
		}
	}
}

// claimsWhole is why an archive is not what it says it is, or "".
func claimsWhole(archive []byte, res Result) string {
	tr := tar.NewReader(bytes.NewReader(archive))
	var config imageConfig
	var diffID string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err.Error()
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return err.Error()
		}
		switch h.Name {
		case "layer.tar":
			if int64(len(data)) != res.LayerSize {
				return fmt.Sprintf("a layer of %d bytes, not %d", len(data), res.LayerSize)
			}
			sum := sha256.Sum256(data)
			diffID = "sha256:" + hex.EncodeToString(sum[:])
			lr := tar.NewReader(bytes.NewReader(data))
			for {
				lh, err := lr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return "the layer: " + err.Error()
				}
				if n, err := io.Copy(io.Discard, lr); err != nil || n != lh.Size { //nolint:gosec // an archive the test wrote
					return fmt.Sprintf("%s: %d bytes of %d, %v", lh.Name, n, lh.Size, err)
				}
			}
		case "config.json":
			if err := json.Unmarshal(data, &config); err != nil {
				return err.Error()
			}
		}
	}
	if diffID == "" || diffID != res.DiffID || !slices.Equal(config.RootFS.DiffIDs, []string{diffID}) {
		return fmt.Sprintf("diff id %s, result %s, config %v", diffID, res.DiffID, config.RootFS.DiffIDs)
	}
	return ""
}

// TestPasswdAndGroup: an image with Apptainer's action starts through the
// start script, whose /etc/passwd and /etc/group any user may write: the
// image's own, or empty ones where it has none.
func TestPasswdAndGroup(t *testing.T) {
	image := siftest.Wrap(fixture(t, "apptainer.sqfs"), siftest.Squash, "02")
	archive, res := convert(t, image, Options{})
	layer, config, _, _ := unpack(t, archive)
	if !slices.Equal(config.Config.Entrypoint, []string{startScript, execAction}) {
		t.Errorf("entrypoint %v", config.Config.Entrypoint)
	}
	byName := map[string]layerEntry{}
	for _, e := range layer {
		if _, ok := byName[e.h.Name]; ok {
			t.Errorf("%s is in the layer twice", e.h.Name)
		}
		byName[e.h.Name] = e
	}
	if e := byName["etc/passwd"]; e.h == nil || e.h.Mode != 0o666 || string(e.data) != "root:x:0:0:root:/root:/bin/sh\n" {
		t.Errorf("etc/passwd: %+v", e)
	}
	if e := byName["etc/group"]; e.h == nil || e.h.Mode != 0o666 || len(e.data) != 0 {
		t.Errorf("etc/group: %+v", e)
	}
	if e := byName[startDir+"/"]; e.h == nil || e.h.Typeflag != tar.TypeDir {
		t.Error("no directory for the start script")
	}
	if e := byName[startScript[1:]]; e.h == nil || e.h.Mode != 0o755 || string(e.data) != startText {
		t.Errorf("the start script: %+v", e.h)
	}
	if res.Files != len(layer) {
		t.Errorf("%d files said, %d in the layer", res.Files, len(layer))
	}
	// Without Apptainer's action, nothing is added or changed.
	archive, _ = convert(t, siftest.Wrap(fixture(t, "gzip.sqfs"), siftest.Squash, "02"), Options{})
	layer, _, _, _ = unpack(t, archive)
	for _, e := range layer {
		if strings.HasPrefix(e.h.Name, "etc") || strings.HasPrefix(e.h.Name, ".singularity.d") {
			t.Errorf("%s was added", e.h.Name)
		}
	}
}

// TestStartScript: the start script adds the job's user and group once,
// named as the job's ad says, and runs its arguments.
func TestStartScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no shell")
	}
	for _, c := range []struct {
		name, passwd, group, owner, wantPasswd, wantGroup string
	}{
		{"added", "root:x:0:0:root:/root:/bin/sh\n", "root:x:0:\n", `Owner = "alice"`,
			"root:x:0:0:root:/root:/bin/sh\nalice:x:1900000001:1900000002:alice:/home/job:/bin/sh\n", "root:x:0:\nalice:x:1900000002:\n"},
		{"there already", "u:x:1900000001:5::/:/bin/sh\n", "g:x:1900000002:\n", `Owner = "alice"`,
			"u:x:1900000001:5::/:/bin/sh\n", "g:x:1900000002:\n"},
		{"no newline at the end", "root:x:0:0:root:/root:/bin/sh", "", `Owner = "a b"`,
			"root:x:0:0:root:/root:/bin/sh\njob:x:1900000001:1900000002:job:/home/job:/bin/sh\n", "job:x:1900000002:\n"},
		{"no ad", "", "", "",
			"job:x:1900000001:1900000002:job:/home/job:/bin/sh\n", "job:x:1900000002:\n"},
	} {
		dir := t.TempDir()
		write := func(name, text string) string {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}
		status := write("status", "Name:\tsh\nUid:\t1900000001\t1900000001\t1900000001\t1900000001\nGid:\t1900000002\t1900000002\t1900000002\t1900000002\n")
		passwd, group := write("passwd", c.passwd), write("group", c.group)
		script := strings.NewReplacer("/proc/self/status", status, "/etc/passwd", passwd, "/etc/group", group).Replace(startText)
		env := []string{"PATH=" + os.Getenv("PATH"), "HOME=/home/job"}
		if c.owner != "" {
			env = append(env, "_CONDOR_JOB_AD="+write("job.ad", "ClusterId = 1\n"+c.owner+"\nProcId = 0\n"))
		}
		cmd := exec.CommandContext(context.Background(), sh, "-c", script, "start", "echo", "ran") //nolint:gosec // a test
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != "ran\n" {
			t.Errorf("%s: %q %v", c.name, out, err)
		}
		if got, _ := os.ReadFile(passwd); string(got) != c.wantPasswd { //nolint:gosec // a test's file
			t.Errorf("%s: passwd %q", c.name, got)
		}
		if got, _ := os.ReadFile(group); string(got) != c.wantGroup { //nolint:gosec // a test's file
			t.Errorf("%s: group %q", c.name, got)
		}
	}
}

// TestInspect: the superblock says how many inodes an image has, and that
// decides the memory it is converted in; and where its data ends, the least
// its layer can be.
func TestInspect(t *testing.T) {
	image := siftest.Wrap(fixture(t, "zstd.sqfs"), siftest.Squash, "02")
	info, err := Inspect(bytes.NewReader(image), int64(len(image)))
	if err != nil || info.Inodes != 18 || info.Compression != "zstd" {
		t.Errorf("%+v %v", info, err)
	}
	if end := mustOpen(t, image).DataEnd(); info.DataEnd != end || end <= 0 {
		t.Errorf("data end %d, not %d", info.DataEnd, end)
	}
	enc := siftest.Wrap(fixture(t, "zstd.sqfs"), siftest.EncryptedSquash, "02")
	if _, err := Inspect(bytes.NewReader(enc), int64(len(enc))); !errors.Is(err, sif.ErrEncrypted) {
		t.Errorf("encrypted: %v", err)
	}
	if m, err := Memory(18); err != nil || m != memoryBase+18*memoryPerInode {
		t.Errorf("%d %v", m, err)
	}
	if m, err := Memory(MaxInodes); err != nil || m != MaxMemory {
		t.Errorf("%d %v", m, err)
	}
	if _, err := Memory(MaxInodes + 1); err == nil {
		t.Error("an image with more inodes than may be converted")
	}
}
