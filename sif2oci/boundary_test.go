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
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// self is the import path of this directory.
const self = "github.com/htcondor/htc-fleet/sif2oci"

// allowed are the modules besides the standard library that the packages
// here may import. .golangci.yml's depguard rule lists the same.
var allowed = []string{
	"github.com/klauspost/compress",
	"github.com/pierrec/lz4/v4",
	"github.com/ulikunitz/xz",
}

// importable is whether a package here may import path.
func importable(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	if !strings.Contains(first, ".") {
		return path != "C"
	}
	for _, p := range append([]string{self}, allowed...) {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// TestBoundary: every Go file under this directory, tests and every
// platform's included, imports only the standard library, packages here
// and the compression libraries, so that the directory stands alone.
func TestBoundary(t *testing.T) {
	files := 0
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "testdata" {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		files++
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			if !importable(p) {
				t.Errorf("%s imports %s", path, p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 10 {
		t.Errorf("only %d files were read", files)
	}
	for _, p := range []string{"fmt", self + "/squashfs", "github.com/klauspost/compress/zstd"} {
		if !importable(p) {
			t.Errorf("%s is refused", p)
		}
	}
	for _, p := range []string{"C", "github.com/htcondor/htc-fleet/linux/htcep", "github.com/htcondor/htc-fleet/sif2ocix", "golang.org/x/sys/unix"} {
		if importable(p) {
			t.Errorf("%s is allowed", p)
		}
	}
}
