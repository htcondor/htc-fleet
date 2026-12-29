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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/sif2oci/internal/fakedocker"
	"github.com/htcondor/htc-fleet/sif2oci/internal/siftest"
	"github.com/htcondor/htc-fleet/sif2oci/name"
)

// containerJob is the ad of a container universe job of a .sif image, as
// condor_submit writes it, in the old ClassAd format.
const containerJob = `ClusterId = 12
JobUniverse = 5
Cmd = "/bin/sh"
WantContainer = true
WantSIF = true
ContainerImage = "IMAGE"
Owner = "someone"
`

func call(t *testing.T, iwd, ad string, args ...string) (int, string, string) {
	t.Helper()
	var out, errs bytes.Buffer
	code := run(args, iwd, strings.NewReader(ad), &out, &errs)
	return code, out.String(), errs.String()
}

// sifDir is a job's directory with a .sif image of this name in it, and
// the image's name.
func sifDir(t *testing.T, file string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	data, err := os.ReadFile(siftest.Image(t, dir, file, "gzip.sqfs")) //nolint:gosec // a test's file
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return dir, hex.EncodeToString(sum[:])
}

func job(image string) string { return strings.Replace(containerJob, "IMAGE", image, 1) }

func dockerOutput(image string) string {
	return `DockerImage = "` + image + `"
WantDocker = true
WantDockerImage = true
WantContainer = false
WantSIF = false
WantSandboxImage = false
DockerPullPolicy = ""
`
}

func TestSIFJob(t *testing.T) {
	dir, sum := sifDir(t, "img.sif")
	want := dockerOutput(name.Of(name.Default, sum))
	for _, ad := range []string{
		job("img.sif"),
		job("/home/someone/images/img.sif"),
		job("osdf:///ns/someone/img.sif"),
		"JobUniverse = 5\nWantDocker = true\nDockerImage = \"img.sif\"\n",
		"jobuniverse = 5\r\ndockerimage = \"img.sif\"\r\ncontainerimage = \"other.sif\"\r\n",
	} {
		code, out, errs := call(t, dir, ad)
		if code != 0 || out != want {
			t.Errorf("%q: exit %d, printed %q, want %q: %s", ad, code, out, want, errs)
		}
	}
	code, out, _ := call(t, dir, job("img.sif"), "--prefix", "registry.example.invalid:5000/site/sif")
	if code != 0 || out != dockerOutput("registry.example.invalid:5000/site/sif:sha256-"+sum) {
		t.Errorf("--prefix: exit %d, printed %q", code, out)
	}
}

func TestOtherJobs(t *testing.T) {
	dir, _ := sifDir(t, "img.sif")
	for _, ad := range []string{
		"",
		"JobUniverse = 5\nCmd = \"/bin/true\"\n",
		"JobUniverse = 5\nWantDocker = true\nDockerImage = \"ubuntu:24.04\"\n",
		"JobUniverse = 5\nWantDocker = true\nDockerImage = \"ubuntu:24.04\"\nContainerImage = \"img.sif\"\n",
		job("/cvmfs/images.example.org/someone/img/"),
		job("docker://ubuntu:24.04"),
		job("img.SIF"),
		"JobUniverse = 7\nContainerImage = \"img.sif\"\n",
		"JobUniverse = 5\nContainerImage = undefined\n",
		"JobUniverse = 5\nContainerImage = strcat(\"img\", \".sif\")\n",
		"JobUniverse = 5\nContainerImage = \"a.sif\" + \"b.sif\"\n",
	} {
		if code, out, errs := call(t, dir, ad); code != 0 || out != "" {
			t.Errorf("%q: exit %d, printed %q: %s", ad, code, out, errs)
		}
	}
}

// held is what is printed for a job that is held with this message.
func held(why string) string {
	return "HookStatusCode = 1\nHookStatusMessage = \"" + why + "\"\n"
}

func TestRefused(t *testing.T) {
	dir, sum := sifDir(t, "img.sif")
	if err := os.WriteFile(filepath.Join(dir, "text.sif"), []byte("not an image\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "dir.sif"), 0o700); err != nil {
		t.Fatal(err)
	}
	outside, _ := sifDir(t, "out.sif")
	if err := os.Symlink(filepath.Join(outside, "out.sif"), filepath.Join(dir, "link.sif")); err != nil {
		t.Fatal(err)
	}
	for ad, want := range map[string]string{
		job("absent.sif"):               held("the .sif image absent.sif is not in the job's directory; it must be transferred with the job"),
		job("dir.sif"):                  held("the .sif image dir.sif is not a file"),
		job("link.sif"):                 held("the .sif image link.sif is not a file"),
		job(name.Of(name.Default, sum)): held("the job names an image under " + name.Default + ", which only .sif images are given"),
		"JobUniverse = 5\nWantDocker = true\nDockerImage = \"docker://" + name.Default + ":latest\"\n": held("the job names an image under " + name.Default + ", which only .sif images are given"),
	} {
		if code, out, errs := call(t, dir, ad); code != 0 || out != want {
			t.Errorf("%q: exit %d, printed %q, want %q: %s", ad, code, out, want, errs)
		}
	}
	code, out, _ := call(t, dir, job("text.sif"))
	if code != 0 || !strings.HasPrefix(out, "HookStatusCode = 1\nHookStatusMessage = \"the .sif image text.sif cannot be converted: ") {
		t.Errorf("text.sif: exit %d, printed %q", code, out)
	}
	if code, out, _ := call(t, filepath.Join(dir, "absent"), job("img.sif")); code != 0 || !strings.HasPrefix(out, "HookStatusCode = 300\n") {
		t.Errorf("no directory: exit %d, printed %q", code, out)
	}
}

func TestEscaping(t *testing.T) {
	dir := t.TempDir()
	// In the old ClassAd format, only a quote is escaped.
	ad := "JobUniverse = 5\nContainerImage = \"in/we\\\"ird\\.sif\"\n"
	want := "HookStatusCode = 1\nHookStatusMessage = \"the .sif image we\\\"ird\\.sif is not in the job's directory; it must be transferred with the job\"\n"
	if code, out, _ := call(t, dir, ad); code != 0 || out != want {
		t.Errorf("exit %d, printed %q, want %q", code, out, want)
	}
	for s, want := range map[string]string{
		``:           `""`,
		`plain`:      `"plain"`,
		`a"b`:        `"a\"b"`,
		`a\b`:        `"a\b"`,
		`a\"b`:       `"a\\"b"`,
		"a\nb\t\x7f": `"a b  "`,
	} {
		got := quote(s)
		if got != want {
			t.Errorf("quote(%q) = %s, want %s", s, got, want)
		}
		if back, ok := unquote(got); !ok || back != strings.Map(func(r rune) rune {
			if r < ' ' || r == 0x7f {
				return ' '
			}
			return r
		}, s) {
			t.Errorf("unquote(%s) = %q, %v", got, back, ok)
		}
	}
	for _, v := range []string{``, `"`, `x`, `"a" + "b"`, `"a`, `a"`} {
		if s, ok := unquote(v); ok {
			t.Errorf("unquote(%s) = %q", v, s)
		}
	}
}

func TestLoad(t *testing.T) {
	dir, sum := sifDir(t, "img.sif")
	image := name.Of(name.Default, sum)
	d := fakedocker.New(t)
	args := []string{"--load", "--docker", d.Path, "--lock-dir", t.TempDir()}
	if code, out, errs := call(t, dir, job("img.sif"), args...); code != 0 || out != dockerOutput(image) {
		t.Errorf("exit %d, printed %q: %s", code, out, errs)
	}
	if !d.Has(image) || d.Count(t, "load") != 1 {
		t.Errorf("calls %q", d.Calls(t))
	}
	if code, out, _ := call(t, dir, job("img.sif"), args...); code != 0 || out != dockerOutput(image) || d.Count(t, "load") != 1 {
		t.Errorf("again: exit %d, printed %q; calls %q", code, out, d.Calls(t))
	}

	d = fakedocker.New(t)
	d.Set(t, "fail-load")
	args[2] = d.Path
	code, out, _ := call(t, dir, job("img.sif"), args...)
	if code != 0 || !strings.HasPrefix(out, "HookStatusCode = 300\nHookStatusMessage = \"the .sif image img.sif could not be loaded: docker load: ") {
		t.Errorf("failing docker: exit %d, printed %q", code, out)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{{"--prefix", "Bad"}, {"--prefix", "sif"}, {"extra"}, {"--nope"}} {
		if code, out, _ := call(t, t.TempDir(), job("img.sif"), args...); code != 2 || out != "" {
			t.Errorf("%q: exit %d, printed %q", args, code, out)
		}
	}
	if code, _, _ := call(t, t.TempDir(), "", "--help"); code != 0 {
		t.Errorf("--help: exit %d", code)
	}
}
