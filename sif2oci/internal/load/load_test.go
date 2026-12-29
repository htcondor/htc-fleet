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

package load

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/htcondor/htc-fleet/sif2oci/internal/fakedocker"
	"github.com/htcondor/htc-fleet/sif2oci/internal/siftest"
	"github.com/htcondor/htc-fleet/sif2oci/name"
)

// setup is a fake docker, a .sif image and the image's name.
func setup(t *testing.T) (fakedocker.Docker, string, string) {
	t.Helper()
	d := fakedocker.New(t)
	path := siftest.Image(t, t.TempDir(), "img.sif", "gzip.sqfs")
	data, err := os.ReadFile(path) //nolint:gosec // a test's file
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return d, path, name.Of(name.Default, hex.EncodeToString(sum[:]))
}

func options(d fakedocker.Docker, t *testing.T) Options {
	return Options{Docker: d.Path, LockDir: t.TempDir()}
}

func TestMissing(t *testing.T) {
	d, path, want := setup(t)
	o := options(d, t)
	o.Tags = []string{"me/img:1"}
	image, err := File(context.Background(), path, o)
	if err != nil {
		t.Fatal(err)
	}
	if image != want {
		t.Errorf("image %q, want %q", image, want)
	}
	if !d.Has(want) || !d.Has("me/img:1") {
		t.Errorf("docker load did not name the image %s and me/img:1: %q", want, d.Calls(t))
	}
	if d.Count(t, "load") != 1 || d.Count(t, "tag") != 0 {
		t.Errorf("calls %q", d.Calls(t))
	}
}

func TestPresent(t *testing.T) {
	d, path, want := setup(t)
	d.Add(t, want)
	image, err := File(context.Background(), path, options(d, t))
	if err != nil || image != want {
		t.Fatalf("File = %q, %v", image, err)
	}
	if calls := d.Calls(t); !slices.Equal(calls, []string{"image inspect --format {{.Id}} " + want}) {
		t.Errorf("calls %q", calls)
	}
}

func TestTagOnly(t *testing.T) {
	d, path, want := setup(t)
	d.Add(t, want)
	o := options(d, t)
	o.Tags = []string{"me/img:1", "me/img:latest"}
	if _, err := File(context.Background(), path, o); err != nil {
		t.Fatal(err)
	}
	if d.Count(t, "load") != 0 || !d.Has("me/img:1") || !d.Has("me/img:latest") {
		t.Errorf("calls %q", d.Calls(t))
	}
	if !slices.Contains(d.Calls(t), "tag "+want+" me/img:1") {
		t.Errorf("calls %q", d.Calls(t))
	}
}

func TestExpect(t *testing.T) {
	d, path, want := setup(t)
	o := options(d, t)
	o.Expect = want
	// Docker has it: the file is not read.
	d.Add(t, want)
	if image, err := File(context.Background(), filepath.Join(t.TempDir(), "absent.sif"), o); err != nil || image != want {
		t.Errorf("File = %q, %v", image, err)
	}
	// Another image's name: nothing is loaded.
	o.Expect = name.Of(name.Default, "0000000000000000000000000000000000000000000000000000000000000000")
	if _, err := File(context.Background(), path, o); !errors.Is(err, ErrNotExpected) {
		t.Errorf("File: %v", err)
	}
	// Not a name under the prefix
	o.Expect = "ubuntu:24.04"
	if _, err := File(context.Background(), path, o); err == nil {
		t.Error("File took ubuntu:24.04")
	}
	if d.Count(t, "load") != 0 {
		t.Errorf("calls %q", d.Calls(t))
	}
	// Its own name, missing: loaded.
	o.Expect = want
	d2, _, _ := setup(t)
	o.Docker = d2.Path
	if image, err := File(context.Background(), path, o); err != nil || image != want || !d2.Has(want) {
		t.Errorf("File = %q, %v; calls %q", image, err, d2.Calls(t))
	}
}

func TestPrefix(t *testing.T) {
	d, path, want := setup(t)
	o := options(d, t)
	o.Prefix = "images.example.invalid/converted"
	image, err := File(context.Background(), path, o)
	sum, _ := name.Parse(name.Default, want)
	if err != nil || image != name.Of(o.Prefix, sum) || !d.Has(image) {
		t.Errorf("File = %q, %v", image, err)
	}
	o.Prefix = "Bad"
	if _, err := File(context.Background(), path, o); err == nil {
		t.Error("File took the prefix Bad")
	}
}

func TestDockerFails(t *testing.T) {
	d, path, want := setup(t)
	d.Set(t, "fail-load")
	o := options(d, t)
	o.Tags = []string{"me/img:1"}
	if _, err := File(context.Background(), path, o); !errors.Is(err, ErrDocker) {
		t.Errorf("File: %v", err)
	}
	if d.Has(want) {
		t.Error("the image is there")
	}

	d, path, _ = setup(t)
	d.Set(t, "fail-inspect")
	if _, err := File(context.Background(), path, options(d, t)); !errors.Is(err, ErrDocker) {
		t.Errorf("File: %v", err)
	}
	if d.Count(t, "load") != 0 {
		t.Errorf("calls %q", d.Calls(t))
	}

	o = options(d, t)
	o.Docker = filepath.Join(t.TempDir(), "no-docker")
	if _, err := File(context.Background(), path, o); !errors.Is(err, ErrDocker) {
		t.Errorf("File: %v", err)
	}
}

func TestNotAnImage(t *testing.T) {
	d, _, _ := setup(t)
	path := filepath.Join(t.TempDir(), "img.sif")
	if err := os.WriteFile(path, []byte("not an image at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := File(context.Background(), path, options(d, t)); err == nil {
		t.Error("File loaded a file that is not an image")
	}
	if _, err := File(context.Background(), t.TempDir(), options(d, t)); err == nil {
		t.Error("File loaded a directory")
	}
	if d.Count(t, "load") != 0 {
		t.Errorf("calls %q", d.Calls(t))
	}
}

func TestConcurrent(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("no lock here")
	}
	d, path, want := setup(t)
	d.Set(t, "slow-load")
	o := options(d, t)
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		wg.Go(func() { _, errs[i] = File(context.Background(), path, o) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if d.Count(t, "load") != 1 || !d.Has(want) {
		t.Errorf("calls %q", d.Calls(t))
	}
}

func TestHashed(t *testing.T) {
	d, path, want := setup(t)
	f, err := os.Open(path) //nolint:gosec // a test's file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	sum, _ := name.Parse(name.Default, want)
	if image, err := Hashed(context.Background(), f, st, sum, options(d, t)); err != nil || image != want || !d.Has(want) {
		t.Errorf("Hashed = %q, %v", image, err)
	}
}
