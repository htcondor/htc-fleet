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

package dockerwrap

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTheStarterSeesAUsersNameOnlyWithTheImagesOwn(t *testing.T) {
	old := "ghcr.io/x/htc-ep:sha256-" + strings.Repeat("d", 64)
	listing := strings.Join([]string{
		"chtc-job/python:3.12 aaa 100MB",
		"htcondor.org/a_at_x/python:3.12 aaa 100MB",
		"htcondor.org/b_at_x/python:3.12 aaa 100MB",
		"htcondor.org/b_at_x/alpine:3.22 bbb 10MB",
		"chtc-job/registry_682e6578616d706c653a35303030.hex/x:v1 ccc 5MB",
		"htcondor.org/a_at_x/registry_682e6578616d706c653a35303030.hex/x:v1 ccc 5MB",
		"htcondor.org/a_at_x/" + old + " ddd 1GB",
		"ghcr.io/x/htc-ep:<none> eee 1GB",
		"htcondor.org/owner/ubuntu:24.04 fff 80MB",
		"chtc-job/a_b.c/x:1 ggg 1MB",
	}, "\n") + "\n"
	want := strings.Join([]string{
		"python:3.12 aaa 100MB",
		"htcondor.org/a_at_x/python:3.12 aaa 100MB",
		"htcondor.org/b_at_x/python:3.12 aaa 100MB",
		"h.example:5000/x:v1 ccc 5MB",
		"htcondor.org/a_at_x/h.example:5000/x:v1 ccc 5MB",
		"htcondor.org/a_at_x/" + old + " ddd 1GB",
	}, "\n") + "\n"
	if got := testWrapper(settings, nil).starterView(listing); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// fakeDocker stands in for Docker, with images of the given names. A name
// in stuck cannot be removed. It returns the names that are left.
func fakeDocker(t *testing.T, names, stuck []string) func() []string {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, lines []string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("names", names)
	write("stuck", stuck)
	script := `#!/bin/sh
d=$(dirname "$0")
case $1 in
images) cat "$d/names" ;;
image) grep -qxF "$5" "$d/names" ;;
load) cat "$4" >> "$d/names" ;;
rmi)
    grep -qxF "$2" "$d/stuck" && { echo "conflict: $2" >&2; exit 1; }
    grep -qxF "$2" "$d/names" || { echo "No such image: $2" >&2; exit 1; }
    grep -vxF "$2" "$d/names" > "$d/new"; mv "$d/new" "$d/names"; echo "Untagged: $2" ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700); err != nil { //nolint:gosec // a script for the test
		t.Fatal(err)
	}
	was := docker
	docker = filepath.Join(dir, "docker")
	t.Cleanup(func() { docker = was })
	return func() []string {
		b, err := os.ReadFile(filepath.Join(dir, "names")) //nolint:gosec // the test's own file
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(string(b))
	}
}

func TestRemovingAnImageRemovesEveryUsersNameForIt(t *testing.T) {
	left := fakeDocker(t, []string{"chtc-job/python:3.12", "htcondor.org/a_at_x/python:3.12", "htcondor.org/b_at_x/python:3.12",
		"chtc-job/alpine:3.22", "htcondor.org/a_at_x/alpine:3.22"}, nil)
	w := testWrapper(settings, nil)
	ctx := context.Background()
	// As the starter lets an image go: the user's name, then the image's own.
	if code := w.remove(ctx, "htcondor.org/a_at_x/python:3.12"); code != 0 {
		t.Fatal(code)
	}
	if got := left(); !slices.Contains(got, "chtc-job/python:3.12") || !slices.Contains(got, "htcondor.org/b_at_x/python:3.12") {
		t.Fatalf("another user's name is left, and the image must stay: %q", got)
	}
	if code := w.remove(ctx, "python:3.12"); code != 0 {
		t.Fatal(code)
	}
	if got, want := left(), []string{"chtc-job/alpine:3.22", "htcondor.org/a_at_x/alpine:3.22"}; !slices.Equal(got, want) {
		t.Errorf("left %q, not %q", got, want)
	}
	// The last user's name takes the image's own with it.
	if code := w.remove(ctx, "htcondor.org/a_at_x/alpine:3.22"); code != 0 {
		t.Fatal(code)
	}
	if got := left(); len(got) != 0 {
		t.Errorf("left %q", got)
	}
}

func TestAnImageStaysWhileAUsersNameForItCannotGo(t *testing.T) {
	left := fakeDocker(t, []string{"chtc-job/python:3.12", "htcondor.org/a_at_x/python:3.12", "htcondor.org/b_at_x/python:3.12"},
		[]string{"htcondor.org/b_at_x/python:3.12"})
	if code := testWrapper(settings, nil).remove(context.Background(), "python:3.12"); code == 0 {
		t.Error("removed")
	}
	if got, want := left(), []string{"chtc-job/python:3.12", "htcondor.org/b_at_x/python:3.12"}; !slices.Equal(got, want) {
		t.Errorf("left %q, not %q", got, want)
	}
}

func TestThisMachinesOwnImageIsNotRemoved(t *testing.T) {
	left := fakeDocker(t, []string{own, "htcondor.org/a_at_x/by_digest.sha256/ghcr.io/x/htc-ep:sha256-" + strings.Repeat("a", 64)}, nil)
	w := testWrapper(settings, nil)
	if code := w.remove(context.Background(), "htcondor.org/a_at_x/"+own); code != 0 {
		t.Fatal(code)
	}
	if code := w.main([]string{"rmi", own}); code == 0 {
		t.Error("removed this machine's own image")
	}
	if got := left(); !slices.Equal(got, []string{own}) {
		t.Errorf("left %q", got)
	}
}

func TestImagesThatNoUserHasANameForAreRemovedAtTheStart(t *testing.T) {
	left := fakeDocker(t, []string{"chtc-job/python:3.12", "htcondor.org/a_at_x/python:3.12", "chtc-job/alpine:3.22", own}, nil)
	testWrapper(settings, nil).removeUnnamed(context.Background())
	if got, want := left(), []string{"chtc-job/python:3.12", "htcondor.org/a_at_x/python:3.12", own}; !slices.Equal(got, want) {
		t.Errorf("left %q, not %q", got, want)
	}
}

// fakeSkopeo stands in for skopeo, and returns the images it downloaded.
func fakeSkopeo(t *testing.T) func() []string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
dest=${5#docker-archive:}
echo "${dest#*:}" > "${dest%%:*}"
echo "${4#docker://}" >> "$(dirname "$0")/log"
`
	if err := os.WriteFile(filepath.Join(dir, "skopeo"), []byte(script), 0o700); err != nil { //nolint:gosec // a script for the test
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	was := downloads
	downloads = t.TempDir()
	t.Cleanup(func() { downloads = was })
	return func() []string {
		b, _ := os.ReadFile(filepath.Join(dir, "log")) //nolint:gosec // the test's own file
		return strings.Fields(string(b))
	}
}

func TestCreatingAContainerDownloadsItsImageAgainIfItIsGone(t *testing.T) {
	digest := strings.Repeat("e", 64)
	left := fakeDocker(t, []string{"htcondor.org/a_at_x/alpine:3.22", "chtc-job/by_digest.sha256/a/b:sha256-" + digest}, nil)
	downloaded := fakeSkopeo(t)
	w := testWrapper(settings, nil)
	ctx := context.Background()
	for _, image := range []string{"alpine:3.22", "a/b@sha256:" + digest, own} {
		if code := w.redownload(ctx, with(starter, []string{image, "x"})); code != 0 {
			t.Fatalf("%s: %d", image, code)
		}
	}
	if got := downloaded(); !slices.Equal(got, []string{"alpine:3.22"}) {
		t.Errorf("downloaded %q", got)
	}
	if got := left(); !slices.Contains(got, "chtc-job/alpine:3.22") {
		t.Errorf("left %q", got)
	}
	// The user's name for it is the starter's to give, as before.
	if out, err := w.translate([]string{"tag", "alpine:3.22", "htcondor.org/b_at_x/alpine:3.22"}); err != nil ||
		!slices.Equal(out, []string{"tag", "chtc-job/alpine:3.22", "htcondor.org/b_at_x/alpine:3.22"}) {
		t.Errorf("%q, %v", out, err)
	}
	if code := w.redownload(ctx, with(starter, []string{"htcondor.org/a_at_x/alpine:3.22", "x"})); code == 0 {
		t.Error("a user's name for an image was taken for the job's")
	}
	if got := downloaded(); len(got) != 1 {
		t.Errorf("downloaded %q", got)
	}
}
