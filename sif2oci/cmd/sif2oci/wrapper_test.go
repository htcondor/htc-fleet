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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/sif2oci/internal/fakedocker"
	"github.com/htcondor/htc-fleet/sif2oci/internal/siftest"
	"github.com/htcondor/htc-fleet/sif2oci/name"
)

// TestMain runs the command, not the tests, for the docker wrapper's test.
func TestMain(m *testing.M) {
	if os.Getenv("SIF2OCI_TEST_AS_COMMAND") != "" {
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// TestDockerWrapper runs examples/docker-wrapper.sh as HTCondor would.
func TestDockerWrapper(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d := fakedocker.New(t)
	dir := t.TempDir()
	siftest.Image(t, dir, "a-other.sif", "xz.sqfs")
	data, err := os.ReadFile(siftest.Image(t, dir, "img.sif", "gzip.sqfs")) //nolint:gosec // a test's file
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	image := name.Of(name.Default, hex.EncodeToString(sum[:]))
	wrapper := func(args ...string) (int, string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "sh", append([]string{filepath.Join("..", "..", "examples", "docker-wrapper.sh")}, args...)...) //nolint:gosec // the test's own script
		cmd.Env = append(os.Environ(), "SIF2OCI_DOCKER="+d.Path, "SIF2OCI="+self, "SIF2OCI_TEST_AS_COMMAND=1", "TMPDIR="+t.TempDir(), "SIF2OCI_LOCK_DIR="+filepath.Join(t.TempDir(), "locks"))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return exit.ExitCode(), stderr.String()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0, stderr.String()
	}

	if code, stderr := wrapper("pull", "-q", image); code != 0 || d.Count(t, "pull") != 0 {
		t.Errorf("pull: exit %d: %s; calls %q", code, stderr, d.Calls(t))
	}
	if code, _ := wrapper("pull", "-q", "ubuntu:24.04"); code != 0 || d.Count(t, "pull -q ubuntu:24.04") != 1 {
		t.Errorf("pull ubuntu: exit %d; calls %q", code, d.Calls(t))
	}
	create := []string{"create", "--name", "HTCJob1", "--volume", dir + ":" + dir, "--workdir", dir, "--user", "1000:1000", image, "/bin/sh", "-c", "true"}
	if code, stderr := wrapper(create...); code != 0 {
		t.Fatalf("create: exit %d: %s", code, stderr)
	}
	if !d.Has(image) || d.Count(t, "load") != 1 || !slices.Contains(d.Calls(t), strings.Join(create, " ")) {
		t.Errorf("create: calls %q", d.Calls(t))
	}
	// Docker has it now.
	if code, stderr := wrapper(create...); code != 0 || d.Count(t, "load") != 1 {
		t.Errorf("create again: exit %d: %s; calls %q", code, stderr, d.Calls(t))
	}
	// Not a .sif job's image: as it is
	if code, _ := wrapper("create", "--workdir", dir, "ubuntu:24.04", "true"); code != 0 || d.Count(t, "create --workdir "+dir+" ubuntu:24.04 true") != 1 {
		t.Errorf("create ubuntu: exit %d; calls %q", code, d.Calls(t))
	}
	// No file is the image.
	missing := name.Of(name.Default, strings.Repeat("0", 64))
	if code, stderr := wrapper("create", "--workdir="+dir, missing, "true"); code != 1 || !strings.Contains(stderr, "is the image "+missing) {
		t.Errorf("create of another image: exit %d: %s", code, stderr)
	}
	if code, _ := wrapper("create", missing, "true"); code != 1 {
		t.Errorf("create without --workdir: exit %d", code)
	}
	if d.Count(t, "create") != 3 {
		t.Errorf("calls %q", d.Calls(t))
	}
}
