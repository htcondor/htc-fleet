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
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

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

// TestSIFImageCommand: sif-image checks the file's SHA-256 and writes the
// archive with every name given; --inspect says what the superblock says,
// and the file's size. A bare squashfs file is an image as a .sif file is.
func TestSIFImageCommand(t *testing.T) {
	image, err := os.ReadFile("../../sif2oci/squashfs/testdata/gzip.sqfs")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.sif"), image, 0o600); err != nil { //nolint:gosec // a test directory
		t.Fatal(err)
	}
	t.Chdir(dir)
	sum := sha256.Sum256(image)
	hexSum := hex.EncodeToString(sum[:])
	var out, errs bytes.Buffer
	if err := run([]string{"--inspect", "--", "a.sif"}, &out, &errs); err != nil {
		t.Fatal(err)
	}
	var info Inspected
	if err := json.Unmarshal(out.Bytes(), &info); err != nil || info.Inodes != 18 || info.File != int64(len(image)) {
		t.Errorf("%s %v", out.String(), err)
	}
	out.Reset()
	if err := run([]string{"--sha256", hexSum, "--tag", "x/one:1", "--tag", "x/two:2", "--", "a.sif"}, &out, &errs); err != nil {
		t.Fatal(err)
	}
	manifest := repoTags(t, out.Bytes())
	if len(manifest) != 1 || !slices.Equal(manifest[0].RepoTags, []string{"x/one:1", "x/two:2"}) {
		t.Errorf("%+v", manifest)
	}
	for _, args := range [][]string{
		{"--sha256", strings.Repeat("0", 64), "--tag", "x/one:1", "--", "a.sif"},
		{"--sha256", hexSum, "--", "a.sif"},
		{"--sha256", hexSum, "--tag", "x/one:1", "--", "../a.sif"},
		{"--inspect", "--", "none.sif"},
		{"--inspect", "--read", "--", "a.sif"},
	} {
		out.Reset()
		if err := run(args, &out, &errs); err == nil || out.Len() != 0 {
			t.Errorf("%v: %v, %d bytes", args, err, out.Len())
		}
	}
}

// TestSIFImageRead: --read writes a regular file in the directory as it is,
// and nothing of a link, a directory, a FIFO, a file of more than MaxRead
// bytes or one that is not there.
func TestSIFImageRead(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("ad", []byte("A = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if err := run([]string{"--read", "--", "ad"}, &out, &errs); err != nil || out.String() != "A = 1\n" {
		t.Errorf("%q %v", out.String(), err)
	}
	if err := os.Symlink("ad", "link"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("dir", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo("fifo", 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("big", make([]byte, MaxRead+1), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"link", "dir", "fifo", "big", "gone", "../ad"} {
		out.Reset()
		if err := run([]string{"--read", "--", name}, &out, &errs); err == nil || out.Len() != 0 {
			t.Errorf("%s: %v, %d bytes", name, err, out.Len())
		}
	}
}

// repoTags reads the manifest of an archive that sif-image wrote.
func repoTags(t *testing.T, archive []byte) []struct{ RepoTags []string } {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(archive))
	for {
		h, err := tr.Next()
		if err != nil {
			t.Fatalf("no manifest: %v", err)
		}
		if h.Name != "manifest.json" {
			continue
		}
		var m []struct{ RepoTags []string }
		if err := json.NewDecoder(tr).Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
}
