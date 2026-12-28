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

package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/sif2oci"
	"github.com/htcondor/htc-fleet/sif2oci/internal/siftest"
)

// image writes a .sif image of a test file system and is its path.
func image(t *testing.T, name string, fsType int32) string {
	t.Helper()
	fsys, err := os.ReadFile(filepath.Join("..", "..", "squashfs", "testdata", name)) //nolint:gosec // the tests' own files
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "img.sif")
	if err := os.WriteFile(path, siftest.Wrap(fsys, fsType, "02"), 0o600); err != nil { //nolint:gosec // a test directory
		t.Fatal(err)
	}
	return path
}

func call(args ...string) (code int, stdout, stderr string) {
	var out, errs bytes.Buffer
	code = run(args, &out, &errs)
	return code, out.String(), errs.String()
}

// checkArchive checks an archive as "docker load" reads it: a manifest that
// names the configuration, the layer and the tags, and a configuration
// whose diff id is the layer's SHA-256.
func checkArchive(t *testing.T, archive []byte, tags []string) {
	t.Helper()
	files := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(archive))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name] = data
	}
	var manifest []struct {
		Config   string
		RepoTags []string
		Layers   []string
	}
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest) != 1 || manifest[0].Config != "config.json" || !slices.Equal(manifest[0].Layers, []string{"layer.tar"}) ||
		!slices.Equal(manifest[0].RepoTags, tags) {
		t.Fatalf("manifest %+v", manifest)
	}
	var config struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
		Config       struct{ Entrypoint []string }
		RootFS       struct {
			Type    string   `json:"type"`
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(files["config.json"], &config); err != nil {
		t.Fatal(err)
	}
	layer := files["layer.tar"]
	sum := sha256.Sum256(layer)
	if config.Architecture != "amd64" || config.OS != "linux" || config.RootFS.Type != "layers" ||
		!slices.Equal(config.RootFS.DiffIDs, []string{"sha256:" + hex.EncodeToString(sum[:])}) {
		t.Errorf("config %+v", config)
	}
	if !slices.Equal(config.Config.Entrypoint, []string{"/.singularity.d/sif2oci/start", "/.singularity.d/actions/exec"}) {
		t.Errorf("entrypoint %v", config.Config.Entrypoint)
	}
	lr := tar.NewReader(bytes.NewReader(layer))
	n := 0
	for {
		h, err := lr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.Copy(io.Discard, lr); err != nil || got != h.Size { //nolint:gosec // an archive the test wrote
			t.Errorf("%s: %d bytes of %d, %v", h.Name, got, h.Size, err)
		}
		n++
	}
	if n == 0 {
		t.Error("an empty layer")
	}
}

// TestHelp: -h says what the command does and how to use it.
func TestHelp(t *testing.T) {
	code, out, errs := call("-h")
	if code != 0 || out != "" || !strings.Contains(errs, "docker load") || !strings.Contains(errs, "usage:") || !strings.Contains(errs, "-inspect") {
		t.Errorf("%d %q %q", code, out, errs)
	}
	for _, args := range [][]string{{}, {"a.sif", "b.sif"}, {"--inspect", "-t", "x", "a.sif"}, {"--nope", "a.sif"}, {"-t", "", "a.sif"}} {
		if code, out, _ := call(args...); code != 2 || out != "" {
			t.Errorf("%v: %d %q", args, code, out)
		}
	}
}

// TestConvert: the archive, to a file or to standard output, is one that
// "docker load" takes, with every tag given.
func TestConvert(t *testing.T) {
	img := image(t, "apptainer.sqfs", siftest.Squash)
	out := filepath.Join(t.TempDir(), "img.tar")
	tags := []string{"me/img:1", "me/img:latest"}
	if code, stdout, errs := call("-t", tags[0], "--tag", tags[1], "-o", out, img); code != 0 || stdout != "" || errs != "" {
		t.Fatalf("%d %q %q", code, stdout, errs)
	}
	archive, err := os.ReadFile(out) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	checkArchive(t, archive, tags)
	code, stdout, errs := call("-t", tags[0], "-t", tags[1], img)
	if code != 0 || errs != "" || stdout != string(archive) {
		t.Errorf("standard output: %d, %d bytes, %q", code, len(stdout), errs)
	}
	// Freeing the image's blocks changes nothing in the archive.
	code, stdout, errs = call("--punch", "-t", tags[0], "-t", tags[1], img)
	if code != 0 || stdout != string(archive) || errs != "" && !strings.Contains(errs, "kept whole") {
		t.Errorf("--punch: %d, %d bytes, %q", code, len(stdout), errs)
	}
}

// TestInspect: --inspect says where the file system is, how it is
// compressed, how many inodes it has, its size and the memory converting it
// takes.
func TestInspect(t *testing.T) {
	img := image(t, "zstd.sqfs", siftest.Squash)
	data, err := os.ReadFile(img) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	info, err := sif2oci.Inspect(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	memory, _ := sif2oci.Memory(info.Inodes)
	code, out, errs := call("--inspect", img)
	if code != 0 || errs != "" {
		t.Fatalf("%d %q", code, errs)
	}
	for _, want := range []string{
		"partition:    SquashFS at byte 8192,",
		"architecture: amd64\n",
		"compression:  zstd, blocks of 4096 bytes\n",
		fmt.Sprintf("inodes:       %d\n", info.Inodes),
		fmt.Sprintf("data size:    %d bytes", info.DataEnd),
		"memory:       " + mib(memory) + " to convert it\n",
		"disk:         at least " + mib(sif2oci.Need(info.DataEnd)),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}

// TestRefused: an encrypted image, a file that is no image, a missing file
// and an output that cannot be written are errors, and leave no archive.
func TestRefused(t *testing.T) {
	enc := image(t, "gzip.sqfs", siftest.EncryptedSquash)
	script := filepath.Join(t.TempDir(), "script.sif")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho no\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	good := image(t, "gzip.sqfs", siftest.Squash)
	dir := t.TempDir()
	for _, c := range []struct {
		name string
		args []string
		says string
	}{
		{"encrypted", []string{"-o", filepath.Join(dir, "a.tar"), enc}, "encrypted"},
		{"encrypted, inspected", []string{"--inspect", enc}, "encrypted"},
		{"not an image", []string{"-o", filepath.Join(dir, "a.tar"), script}, "neither a .sif image nor a squashfs file system"},
		{"missing", []string{filepath.Join(dir, "none.sif")}, "none.sif"},
		{"a directory", []string{dir}, "not a regular file"},
		{"unwritable output", []string{"-o", filepath.Join(dir, "missing", "a.tar"), good}, "a.tar"},
	} {
		code, out, errs := call(c.args...)
		if code != 1 || out != "" || !strings.HasPrefix(errs, "sif2oci: ") || !strings.Contains(errs, c.says) {
			t.Errorf("%s: %d, %d bytes, %q", c.name, code, len(out), errs)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// TestOutputIsTheImage: -o naming the image itself, or a link to it, is
// refused, and the image is left as it was.
func TestOutputIsTheImage(t *testing.T) {
	img := image(t, "gzip.sqfs", siftest.Squash)
	want, err := os.ReadFile(img) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(img), "link.tar")
	if err := os.Symlink(img, link); err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{img, link} {
		code, out, errs := call("-o", output, img)
		if code != 1 || out != "" || !strings.Contains(errs, "is the image to convert") {
			t.Errorf("%s: %d, %d bytes, %q", output, code, len(out), errs)
		}
		if got, err := os.ReadFile(img); err != nil || !bytes.Equal(got, want) { //nolint:gosec // the test's own file
			t.Errorf("%s: the image changed: %v", output, err)
		}
	}
	if left, _ := os.ReadDir(filepath.Dir(img)); len(left) != 2 {
		t.Errorf("left %v", left)
	}
}

// TestFailedOutputLeavesTheFile: a conversion that fails leaves a file that
// was at FILE as it was, and nothing else; one that succeeds replaces it.
func TestFailedOutputLeavesTheFile(t *testing.T) {
	enc := image(t, "gzip.sqfs", siftest.EncryptedSquash)
	good := image(t, "apptainer.sqfs", siftest.Squash)
	dir := t.TempDir()
	output := filepath.Join(dir, "a.tar")
	if err := os.WriteFile(output, []byte("an earlier archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := call("-o", output, enc); code != 1 || !strings.Contains(errs, "encrypted") {
		t.Fatalf("%d %q", code, errs)
	}
	if got, err := os.ReadFile(output); err != nil || string(got) != "an earlier archive" { //nolint:gosec // the test's own file
		t.Errorf("%q, %v", got, err)
	}
	if code, _, errs := call("-o", output, good); code != 0 || errs != "" {
		t.Fatalf("%d %q", code, errs)
	}
	archive, err := os.ReadFile(output) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	checkArchive(t, archive, nil)
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("left %v", left)
	}
}
