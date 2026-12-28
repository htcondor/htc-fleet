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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/htcondor/htc-fleet/linux/squashfs"
)

// sif wraps a file system in a .sif image as Apptainer lays one out: a
// header, a deffile and a partition descriptor, padding, then the data.
func sif(fsys []byte, fsType int32, arch string) []byte {
	const partType = partPrimary
	const descs = 3
	dataOff := int64(4096)
	head := make([]byte, headerSize)
	copy(head, "#!/usr/bin/env run-singularity\n")
	copy(head[32:], sifMagic)
	copy(head[42:], "01\x00")
	copy(head[45:], "04\x00")
	le := binary.LittleEndian
	le.PutUint64(head[64:], 1700000000)
	le.PutUint64(head[88:], descs)
	le.PutUint64(head[96:], headerSize)
	le.PutUint64(head[104:], descs*descriptorSize)
	le.PutUint64(head[112:], uint64(dataOff))
	desc := make([]byte, descs*descriptorSize)
	def := []byte("Bootstrap: docker\nFrom: alpine\n")
	put := func(i int, kind int32, at, size int64) []byte {
		d := desc[i*descriptorSize:]
		le.PutUint32(d, uint32(kind))
		d[4] = 1
		le.PutUint32(d[5:], uint32(i+1))
		le.PutUint64(d[17:], uint64(at))
		le.PutUint64(d[25:], uint64(size))
		return d
	}
	put(0, 0x4001, dataOff, int64(len(def)))
	fsAt := dataOff + 4096
	d := put(1, dataPartition, fsAt, int64(len(fsys)))
	le.PutUint32(d[201:], uint32(fsType))
	le.PutUint32(d[205:], uint32(partType))
	copy(d[209:], arch)
	out := slices.Concat(head, desc)
	out = append(out, make([]byte, dataOff-int64(len(out)))...)
	out = append(out, def...)
	out = append(out, make([]byte, fsAt-int64(len(out)))...)
	return append(out, fsys...)
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "squashfs", "testdata", name)) //nolint:gosec // the tests' own files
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
	res, err := Write(&out, bytes.NewReader(image), int64(len(image)), Image{Tags: []string{"chtc-job/" + LocalName(strings.Repeat("a", 64))}, Labels: map[string]string{"k": "v"}}, opts)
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
			image := sif(fixture(t, name), fsSquash, "02\x00")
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

// TestPartitions: the primary squashfs is found; an encrypted one is
// refused by name; a bare squashfs file is taken whole.
func TestPartitions(t *testing.T) {
	fsys := fixture(t, "gzip.sqfs")
	p, err := FindPartition(bytes.NewReader(sif(fsys, fsSquash, "04\x00")), int64(len(sif(fsys, fsSquash, "04\x00"))))
	if err != nil || p.Offset != 8192 || p.Size != int64(len(fsys)) || p.Arch != "arm64" || p.Created != 1700000000 {
		t.Errorf("%+v %v", p, err)
	}
	enc := sif(fsys, fsEncryptedSquash, "04\x00")
	if _, err := FindPartition(bytes.NewReader(enc), int64(len(enc))); !errors.Is(err, ErrEncrypted) {
		t.Errorf("encrypted: %v", err)
	}
	var out bytes.Buffer
	if _, err := Write(&out, bytes.NewReader(enc), int64(len(enc)), Image{}, Options{}); !errors.Is(err, ErrEncrypted) {
		t.Errorf("converting an encrypted image: %v", err)
	}
	if p, err := FindPartition(bytes.NewReader(fsys), int64(len(fsys))); err != nil || p.Offset != 0 || p.Size != int64(len(fsys)) {
		t.Errorf("bare: %+v %v", p, err)
	}
	if _, err := FindPartition(bytes.NewReader([]byte("#!/bin/sh\necho no\n")), 18); err == nil {
		t.Error("a script is an image")
	}
	short := sif(fsys, fsSquash, "04\x00")
	short = short[:len(short)-100]
	if _, err := FindPartition(bytes.NewReader(short), int64(len(short))); err == nil {
		t.Error("a partition past the end of the file")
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
		image := sif(fixture(t, name), fsSquash, "02\x00")
		want, _ := convert(t, image, Options{})
		for _, pg := range []int64{1, 512, 4096} {
			z := &zeroing{data: bytes.Clone(image)}
			var out bytes.Buffer
			res, err := Write(&out, z, int64(len(image)), Image{Tags: []string{"chtc-job/" + LocalName(strings.Repeat("a", 64))}, Labels: map[string]string{"k": "v"}}, Options{Punch: z.punch, Workers: 4, page: pg})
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
	part, err := FindPartition(bytes.NewReader(image), int64(len(image)))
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
	image := sif(fixture(t, "gzip.sqfs"), fsSquash, "02\x00")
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

// TestNames: names round-trip, and only what they are made from is taken.
func TestNames(t *testing.T) {
	sum := strings.Repeat("0123456789abcdef", 4)
	if n, ok := Parse(LocalName(sum)); !ok || n.SHA256 != sum {
		t.Errorf("local: %+v", n)
	}
	if f, ok := FileName("py-3.12.sif", sum); !ok || !IsConverted(f) {
		t.Error(f)
	} else if n, ok := Parse(f); !ok || n.File != "py-3.12.sif" || n.SHA256 != sum {
		t.Errorf("file: %+v", n)
	}
	for _, bad := range []string{"..", ".", "a b.sif", "a/b.sif", strings.Repeat("a", 97), ""} {
		if f, ok := FileName(bad, sum); ok {
			t.Errorf("%q: %s", bad, f)
		}
	}
	md5 := "md5-" + strings.Repeat("0a1b2c3d", 4)
	name, ok := URLName("/ospool/ap40/data/u/images/py.sif", md5)
	if !ok || !IsConverted(name) {
		t.Fatal(name)
	}
	if n, ok := Parse(name); !ok || n.Path != "/ospool/ap40/data/u/images/py.sif" || n.Checksum != md5 {
		t.Errorf("url: %+v", n)
	}
	for _, bad := range []string{
		Host + "/sif:sha256-" + sum[:63], Host + "/sif:sha256-" + strings.ToUpper(sum), "docker.io/" + LocalName(sum),
		Host + "/url/" + b32.EncodeToString([]byte("/a/../b")) + ":" + md5,
		Host + "/url/" + b32.EncodeToString([]byte("relative")) + ":" + md5,
		Host + "/url/" + b32.EncodeToString([]byte("/a/b")) + ":crc32c-00000000",
		Host + "/url/" + b32.EncodeToString([]byte("/a/b")) + ":sha1-00000000",
		Host + "/url/" + b32.EncodeToString([]byte("/a/b")) + ":" + md5[:35],
		Host + "/file/" + b32.EncodeToString([]byte("..")) + ":sha256-" + sum,
		Host + "/file/" + b32.EncodeToString([]byte("a/b")) + ":sha256-" + sum,
	} {
		if n, ok := Parse(bad); ok {
			t.Errorf("%s: %+v", bad, n)
		}
	}
	if _, ok := URLName("/a/b", "crc32c-00000000"); ok {
		t.Error("a crc32c names an image")
	}
	if _, ok := URLName("/"+strings.Repeat("a", MaxPath), md5); ok {
		t.Error("a path that is too long")
	}
	if IsConverted("docker.io/library/alpine") || !IsConverted("HTC-EP.invalid/x") {
		t.Error("IsConverted")
	}
}

// TestObjectPath: only the federation's plain paths are taken.
func TestObjectPath(t *testing.T) {
	good := map[string]string{
		"osdf:///ospool/ap40/a.sif":              "/ospool/ap40/a.sif",
		"osdf://ospool/ap40/a.sif":               "/ospool/ap40/a.sif",
		"pelican://osg-htc.org/ospool/a.sif":     "/ospool/a.sif",
		"pelican://osg-htc.org:443/ospool/a.sif": "/ospool/a.sif",
	}
	for url, want := range good {
		if got, ok := ObjectPath(url, "osg-htc.org"); !ok || got != want {
			t.Errorf("%s: %q %v", url, got, ok)
		}
	}
	for _, url := range []string{
		"pelican://evil.example/ospool/a.sif", "pelican://osg-htc.org.evil/a.sif", "https://osg-htc.org/a.sif",
		"osdf:///a/../b.sif", "osdf:///a/%2e%2e/b.sif", "osdf:///a.sif?authz=x", "osdf:///a.sif#x", "osdf:///a b.sif",
		"osdf:///", "osdf://", "OSDF:///a.sif", "osdf:///a//b.sif", "osdf:///a/./b.sif", "stash:///a.sif",
	} {
		if got, ok := ObjectPath(url, "osg-htc.org"); ok {
			t.Errorf("%s: %q", url, got)
		}
	}
	if _, ok := ObjectPath("pelican://osg-htc.org/a.sif", ""); ok {
		t.Error("pelican:// without a federation")
	}
}

// serve answers HTTP on a Unix socket.
func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sif")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h} //nolint:gosec // a test
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}

// TestLookup: the checksum names use is read from what Pelican's cache
// sends; without one, or without the cache, there is none.
func TestLookup(t *testing.T) {
	var digest string
	var status int
	socket := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/ospool/a.sif" || r.Header.Get("Want-Digest") == "" {
			w.WriteHeader(400)
			return
		}
		if digest != "" {
			w.Header().Set("Digest", digest)
		}
		w.Header().Set("Content-Length", "1234")
		w.WriteHeader(status)
	})
	for _, c := range []struct {
		digest string
		status int
		want   string
	}{
		{"crc32c=0a1b2c3d,md5=1B2M2Y8AsgTpgAmY7PhCfg==", 200, "md5-d41d8cd98f00b204e9800998ecf8427e"},
		{"md5=1B2M2Y8AsgTpgAmY7PhCfg==", 200, "md5-d41d8cd98f00b204e9800998ecf8427e"},
		{"crc32c=ChssPQ==", 200, ""},
		{"crc32c=0a1b2c3d", 200, ""},
		{"md5=1B2M2Y8AsgTpgAmY7PhCfg==", 500, ""},
		{"adler32=01020304", 200, ""},
		{"", 200, ""},
		{"crc32c=0a1b2c3d", 500, ""},
		{"crc32c=0a1b2c3d0", 200, ""},
	} {
		digest, status = c.digest, c.status
		o, ok := Lookup(context.Background(), socket, "/ospool/a.sif")
		if o.Checksum != c.want || ok != (c.want != "") || ok && o.Size != 1234 {
			t.Errorf("%q, %d: %+v %v", c.digest, c.status, o, ok)
		}
	}
	if _, ok := Lookup(context.Background(), filepath.Join(t.TempDir(), "none"), "/ospool/a.sif"); ok {
		t.Error("an answer without a cache")
	}
}

// TestFetch: what is downloaded is hashed as it is read, and must have the
// crc32c that the cache gives, if it gives one.
func TestFetch(t *testing.T) {
	body := []byte("hello\n")
	var crc string
	socket := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if crc != "" && r.Header.Get("Want-Digest") == "crc32c" {
			w.Header().Set("Digest", "crc32c="+crc)
		}
		_, _ = w.Write(body)
	})
	var got bytes.Buffer
	s, err := Fetch(context.Background(), socket, "/ospool/a.sif", &got)
	if err != nil || !bytes.Equal(got.Bytes(), body) {
		t.Fatal(err)
	}
	if s.SHA256 != "5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03" || s.MD5 != "b1946ac92492d2347c6235b4d2611184" ||
		s.Matches("crc32c-"+s.CRC32C) || !s.Matches("md5-b1946ac92492d2347c6235b4d2611184") || s.Matches("md5-"+strings.Repeat("0", 32)) || s.Size != 6 {
		t.Errorf("%+v", s)
	}
	for _, c := range []struct {
		crc string
		ok  bool
	}{{s.CRC32C, true}, {strings.ToUpper(s.CRC32C), true}, {"00000000", false}} {
		crc = c.crc
		got.Reset()
		if _, err := Fetch(context.Background(), socket, "/ospool/a.sif", &got); (err == nil) != c.ok {
			t.Errorf("crc32c %s: %v", c.crc, err)
		}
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
	image := sif(fixture(t, "gzip.sqfs"), fsSquash, "02\x00")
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
	image := sif(fixture(t, "gzip.sqfs"), fsSquash, "02\x00")
	want, _ := convert(t, image, Options{})
	for _, e := range []error{syscall.EOPNOTSUPP, syscall.EINVAL, errors.ErrUnsupported, syscall.EIO} {
		calls := 0
		var out bytes.Buffer
		res, err := Write(&out, bytes.NewReader(image), int64(len(image)), Image{Tags: []string{"chtc-job/" + LocalName(strings.Repeat("a", 64))}, Labels: map[string]string{"k": "v"}},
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
		image := sif(fixture(t, name), fsSquash, "02\x00")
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
	image := sif(fixture(t, "apptainer.sqfs"), fsSquash, "02\x00")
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
	archive, _ = convert(t, sif(fixture(t, "gzip.sqfs"), fsSquash, "02\x00"), Options{})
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
	image := sif(fixture(t, "zstd.sqfs"), fsSquash, "02\x00")
	info, err := Inspect(bytes.NewReader(image), int64(len(image)))
	if err != nil || info.Inodes != 18 || info.Compression != "zstd" {
		t.Errorf("%+v %v", info, err)
	}
	if end := mustOpen(t, image).DataEnd(); info.DataEnd != end || end <= 0 {
		t.Errorf("data end %d, not %d", info.DataEnd, end)
	}
	enc := sif(fixture(t, "zstd.sqfs"), fsEncryptedSquash, "02\x00")
	if _, err := Inspect(bytes.NewReader(enc), int64(len(enc))); !errors.Is(err, ErrEncrypted) {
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

// TestSIFImageCommand: sif-image checks the file's SHA-256 and writes the
// archive with every name given; --inspect says what the superblock says.
func TestSIFImageCommand(t *testing.T) {
	image := sif(fixture(t, "gzip.sqfs"), fsSquash, "02\x00")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.sif"), image, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	sum := sha256.Sum256(image)
	hexSum := hex.EncodeToString(sum[:])
	var out, errs bytes.Buffer
	if err := run([]string{"--inspect", "--", "a.sif"}, &out, &errs); err != nil {
		t.Fatal(err)
	}
	var info Info
	if err := json.Unmarshal(out.Bytes(), &info); err != nil || info.Inodes != 18 {
		t.Errorf("%s %v", out.String(), err)
	}
	out.Reset()
	if err := run([]string{"--sha256", hexSum, "--tag", "x/one:1", "--tag", "x/two:2", "--", "a.sif"}, &out, &errs); err != nil {
		t.Fatal(err)
	}
	_, _, manifest, _ := unpack(t, out.Bytes())
	if len(manifest) != 1 || !slices.Equal(manifest[0].RepoTags, []string{"x/one:1", "x/two:2"}) {
		t.Errorf("%+v", manifest)
	}
	for _, args := range [][]string{
		{"--sha256", strings.Repeat("0", 64), "--tag", "x/one:1", "--", "a.sif"},
		{"--sha256", hexSum, "--", "a.sif"},
		{"--sha256", hexSum, "--tag", "x/one:1", "--", "../a.sif"},
		{"--inspect", "--", "none.sif"},
	} {
		out.Reset()
		if err := run(args, &out, &errs); err == nil || out.Len() != 0 {
			t.Errorf("%v: %v, %d bytes", args, err, out.Len())
		}
	}
}
