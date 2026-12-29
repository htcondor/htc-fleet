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

package runsif

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestASIFJobGetsTheCacheOnlyWhereTheWrapperGaveIt(t *testing.T) {
	d := t.TempDir()
	was := cache
	cache = d
	defer func() { cache = was }()
	for value, want := range map[string]bool{"": false, "unix://x,+": true} {
		t.Setenv("HTC_EP_PELICAN_CACHE", value)
		command := apptainer("/s", "")
		found := false
		for i := range command[1:] {
			found = found || command[i] == "-B" && command[i+1] == d
		}
		if found != want {
			t.Errorf("%q: %q", value, command)
		}
	}
}

func TestASIFJobOnWSLKeepsTheImagesLibraryPath(t *testing.T) {
	was := exists
	exists = func(p string) bool { return p == "/dev/dxg" }
	defer func() { exists = was }()
	command := apptainer("/s", "")
	i := slices.Index(command, "--env")
	if i < 0 || command[i+1] != "APPEND_LD_LIBRARY_PATH=/usr/lib/wsl/lib" || !slices.Contains(command, "--nv") {
		t.Errorf("%q", command)
	}
	if slices.ContainsFunc(command, func(a string) bool { return strings.HasPrefix(a, "LD_LIBRARY_PATH") }) {
		t.Errorf("it would replace the image's: %q", command)
	}
}

func TestWhereTheJobRuns(t *testing.T) {
	if got := apptainer("/s", "/srv"); got[len(got)-6] != "-B" || got[len(got)-5] != "/s:/srv" || got[len(got)-3] != "/srv" {
		t.Errorf("%q", got)
	}
}

func TestTheJobsAd(t *testing.T) {
	path := t.TempDir() + "/.job.ad"
	text := "Cmd = \"/bin/a\\\\b\\\"c\"\r\nTransferExecutable = false\nContainerImage = \"x.sif\"\nX\nEmpty = \"\"\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	ad, err := jobAd(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"cmd": `/bin/a\b"c`, "transferexecutable": "false", "containerimage": "x.sif", "empty": ""}
	for k, v := range want {
		if ad[k] != v {
			t.Errorf("%s: %q", k, ad[k])
		}
	}
	if len(ad) != len(want) {
		t.Errorf("%q", ad)
	}
}

func TestTheFileOfAnImage(t *testing.T) {
	for url, want := range map[string]string{
		"x.sif":                        "x.sif",
		"osdf:///chtc/x.sif":           "x.sif",
		"https://h.org/a/x.sif?t=1#f":  "x.sif",
		"pelican://[::1]:8443/x.sif":   "x.sif",
		"C:x":                          "x",
		"https://h/dir/imag\u00e9.sif": "imag\u00e9.sif",
		"a b.sif":                      "a b.sif",
		"https://h/a%20b.sif":          "a%20b.sif",
	} {
		if got := imageFile(url); got != want {
			t.Errorf("%q: %q", url, got)
		}
	}
}
