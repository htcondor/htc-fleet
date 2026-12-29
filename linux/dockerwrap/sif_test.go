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
	"archive/tar"
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // as the federation reports it
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/sifimage"
	"github.com/htcondor/htc-fleet/sif2oci"
)

// TestMain runs sif-image in place of the tests when the fake Docker asks.
func TestMain(m *testing.M) {
	if os.Getenv("HTC_TEST_SIF_IMAGE") == "1" {
		os.Exit(sifimage.Main(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fake is Docker for the conversion's tests: its directory, where a test
// leaves files that change what it does, and the job it converts for.
type fake struct {
	t   *testing.T
	dir string
	j   job
}

// fakeScript stands in for Docker. "docker run" runs sif-image, as this
// test binary, in the directory of --workdir, unless run-exit, run-sleep or
// inspect.json say otherwise.
const fakeScript = `#!/bin/sh
d=DIR
echo "$*" >> "$d/calls"
case $1 in
image) grep -qxF "$5" "$d/names" 2>/dev/null ;;
tag)
	if [ -f "$d/tag-gone" ]; then : > "$d/names"; exit 1; fi
	[ ! -f "$d/tag-fails" ] ;;
load)
	[ -f "$d/load-gone" ] && exit 1
	cat > "$d/loaded.tar"; exit "$(cat "$d/load-exit" 2>/dev/null || echo 0)" ;;
container) cat "$d/oom" 2>/dev/null || echo false ;;
run)
	mode=
	for a in "$@"; do case $a in --inspect) mode=inspect ;; --read) mode=read ;; esac; done
	[ -f "$d/run-sleep" ] && exec sleep 30
	if [ "$mode" = inspect ] && [ -f "$d/inspect.json" ]; then cat "$d/inspect.json"; exit 0; fi
	if [ -z "$mode" ] && [ -f "$d/run-exit" ]; then
		printf 'part of an archive'
		echo "sif-image: $(cat "$d/run-msg" 2>/dev/null)" >&2
		exit "$(cat "$d/run-exit")"
	fi
	wd=
	while [ $# -gt 0 ]; do
		case $1 in
		--workdir=*) wd=${1#--workdir=} ;;
		*/sif-image) shift; break ;;
		esac
		shift
	done
	cd "$wd" && HTC_TEST_SIF_IMAGE=1 exec BIN "$@"
	;;
esac
`

func newFake(t *testing.T) *fake {
	t.Helper()
	dir := t.TempDir()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("DIR", dir, "BIN", bin).Replace(fakeScript)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700); err != nil { //nolint:gosec // a script for the test
		t.Fatal(err)
	}
	wasDocker, wasLock, wasDownloads := docker, lockDir, downloadDir
	docker, lockDir, downloadDir = filepath.Join(dir, "docker"), t.TempDir(), filepath.Join(t.TempDir(), ".sif-downloads")
	t.Cleanup(func() { docker, lockDir, downloadDir = wasDocker, wasLock, wasDownloads })
	sandbox := t.TempDir()
	return &fake{t: t, dir: dir, j: job{sandbox: sandbox, workdir: sandbox, uid: "1900000001", gid: "1900000001", shares: "300"}}
}

// shut makes the job's directory one that the wrapper can neither write nor
// read, as HTCondor's user cannot the slot user's, until the test ends, and
// checks then that nothing was left in it or in downloadDir.
func (f *fake) shut() {
	f.t.Helper()
	before, err := os.ReadDir(f.j.workdir)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(f.j.workdir, 0); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		_ = os.Chmod(f.j.workdir, 0o700) //nolint:gosec // the test's directory
		if after, _ := os.ReadDir(f.j.workdir); len(after) != len(before) {
			f.t.Errorf("the job's directory has %v, not %v", after, before)
		}
		if left, _ := os.ReadDir(downloadDir); len(left) != 0 {
			f.t.Errorf("left in %s: %v", downloadDir, left)
		}
	})
}

// downloadRun checks that a run converted a download in a directory of its
// own in downloadDir, as the job's user, and gave up its blocks, without
// the job's sandbox.
func (f *fake) downloadRun(run string) {
	f.t.Helper()
	var volume, workdir string
	for a := range strings.FieldsSeq(run) {
		if v, ok := strings.CutPrefix(a, "--volume="); ok {
			if volume != "" {
				f.t.Errorf("two volumes: %q", run)
			}
			volume = v
		}
		if v, ok := strings.CutPrefix(a, "--workdir="); ok {
			workdir = v
		}
	}
	dir, _, _ := strings.Cut(volume, ":")
	if filepath.Dir(filepath.Dir(dir)) != downloadDir || volume != dir+":"+dir || workdir != dir ||
		!strings.Contains(run, " --user="+f.j.uid+":"+f.j.gid+" ") || !strings.Contains(run, " --punch ") ||
		!strings.HasSuffix(run, " -- "+downloaded) || strings.Contains(run, f.j.sandbox) {
		f.t.Errorf("run %q", run)
	}
}

func (f *fake) set(name, text string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// calls are the commands Docker was given.
func (f *fake) calls() []string {
	b, _ := os.ReadFile(filepath.Join(f.dir, "calls")) //nolint:gosec // the test's file
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (f *fake) runs() []string {
	return slices.DeleteFunc(f.calls(), func(c string) bool { return !strings.HasPrefix(c, "run ") })
}

// loadedTags are the names in the archive that "docker load" read.
func (f *fake) loadedTags() []string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, "loaded.tar"))
	if err != nil {
		f.t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err != nil {
			f.t.Fatalf("no manifest: %v", err)
		}
		if h.Name == "manifest.json" {
			var m []struct{ RepoTags []string }
			data, _ := io.ReadAll(tr)
			if err := json.Unmarshal(data, &m); err != nil || len(m) != 1 {
				f.t.Fatalf("manifest %s: %v", data, err)
			}
			return m[0].RepoTags
		}
	}
}

func image(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../../sif2oci/squashfs/testdata/apptainer.sqfs")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func conversionWrapper(socket string) wrapper {
	w := testWrapper(settings, nil)
	w.cacheSocket = socket
	return w
}

// TestConvertFile: sif-image reads the superblock in a small container,
// then converts the file in one with memory for its inodes and the job's
// CPUs; both containers are removed.
func TestConvertFile(t *testing.T) {
	f := newFake(t)
	data := image(t)
	if err := os.WriteFile(filepath.Join(f.j.workdir, "a.sif"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	f.j.image, _ = sifimage.FileName("a.sif", sha(data))
	if err := conversionWrapper("").convert(t.Context(), f.j); err != nil {
		t.Fatal(err)
	}
	name, shared := "chtc-job/"+f.j.image, "chtc-job/"+sifimage.LocalName(sha(data))
	if tags := f.loadedTags(); !slices.Equal(tags, []string{name, shared}) {
		t.Errorf("tags %v", tags)
	}
	runs := f.runs()
	if len(runs) != 2 || !strings.Contains(runs[0], "--inspect") || !strings.Contains(runs[0], fmt.Sprintf("--memory=%d", inspectMemory)) {
		t.Fatalf("runs %q", runs)
	}
	info, err := sif2oci.Inspect(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	memory, _ := sif2oci.Memory(info.Inodes)
	for _, want := range []string{fmt.Sprintf("--memory=%d ", memory), fmt.Sprintf("--env=GOMEMLIMIT=%d ", memory/10*9), "--cpus=3 ",
		"--env=GOMAXPROCS=3 ", "--network=none ", "--user=1900000001:1900000001 ", "--workdir=" + f.j.workdir + " ", "--tag " + name + " --tag " + shared + " -- a.sif"} {
		if !strings.Contains(runs[1]+" ", want) {
			t.Errorf("no %q in %q", want, runs[1])
		}
	}
	removed := 0
	for _, c := range f.calls() {
		if strings.HasPrefix(c, "rm -f "+conversionName) {
			removed++
		}
	}
	if removed != 2 {
		t.Errorf("%d containers removed: %q", removed, f.calls())
	}
	// Once Docker has it, it is not converted again.
	f.set("names", name+"\n")
	f.set("calls", "")
	if err := conversionWrapper("").convert(t.Context(), f.j); err != nil || len(f.runs()) != 0 {
		t.Errorf("%v, %q", err, f.runs())
	}
	// Nor, with another file's name, is the same image: it is only named.
	f.set("names", shared+"\n")
	f.set("calls", "")
	f.j.image, _ = sifimage.FileName("b.sif", sha(data))
	if err := conversionWrapper("").convert(t.Context(), f.j); err != nil || len(f.runs()) != 0 ||
		!slices.Contains(f.calls(), "tag "+shared+" chtc-job/"+f.j.image) {
		t.Errorf("%v, %q", err, f.calls())
	}
}

// TestConversionMemoryIsTheJobsAtMost: an image whose conversion takes
// more memory than the job has is refused, which holds the job, with how
// much it takes; a job with less than any conversion takes is refused
// before anything runs.
func TestConversionMemoryIsTheJobsAtMost(t *testing.T) {
	data := image(t)
	info, err := sif2oci.Inspect(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	memory, _ := sif2oci.Memory(info.Inodes)
	least, _ := sif2oci.Memory(0)
	for _, c := range []struct {
		name   string
		memory int64
		runs   int
		says   string
	}{
		{"enough", memory - least, 2, ""},
		{"less than the converter's own", 1 << 20, 2, ""},
		{"too little for the image", memory - least - 1, 1, fmt.Sprintf("takes %d MiB of the job's memory, for its %d files", (memory-least+1<<20-1)>>20, info.Inodes)},
	} {
		f := newFake(t)
		if err := os.WriteFile(filepath.Join(f.j.workdir, "a.sif"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		f.j.image, _ = sifimage.FileName("a.sif", sha(data))
		f.j.memory = c.memory
		err := conversionWrapper("").convert(t.Context(), f.j)
		_, refused := errors.AsType[refusal](err)
		if c.says == "" && err != nil || c.says != "" && (!refused || !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%s: %v", c.name, err)
		}
		if runs := f.runs(); len(runs) != c.runs || c.runs == 2 && !strings.Contains(runs[1], fmt.Sprintf("--memory=%d ", memory)) {
			t.Errorf("%s: runs %q", c.name, runs)
		}
	}
	_, j, err := testWrapper(settings, nil).createCommand(t.Context(), with(starter, []string{"alpine"}))
	if err != nil || j.memory <= 0 {
		t.Errorf("%+v %v", j, err)
	}
}

// serveObject serves an object at a path on a Unix socket, as the cache
// does, with its MD5 and crc32c if digest is set. get counts the downloads;
// fail makes them fail.
func serveObject(t *testing.T, path string, body []byte, digest string, fail *atomic.Bool, get *atomic.Int32) string {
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
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { //nolint:gosec // a test
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if digest != "" {
			w.Header().Set("Digest", digest)
		}
		if r.Method == http.MethodGet {
			get.Add(1)
			if fail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}

func md5Of(b []byte) (string, string) {
	s := md5.Sum(b) //nolint:gosec // as the federation reports it
	return "md5-" + hex.EncodeToString(s[:]), "md5=" + base64.StdEncoding.EncodeToString(s[:])
}

// TestConvertObject: an object is downloaded into a directory of its own,
// outside the job's directory, which the wrapper cannot write, converted
// there by the job's user with its blocks given up, under its name and
// that of its SHA-256, and removed; with an image of that SHA-256 already,
// it is only named.
func TestConvertObject(t *testing.T) {
	f := newFake(t)
	f.shut()
	data := image(t)
	sum, digest := md5Of(data)
	var fail atomic.Bool
	var gets atomic.Int32
	socket := serveObject(t, "/ospool/a.sif", data, digest, &fail, &gets)
	f.j.image, _ = sifimage.URLName("/ospool/a.sif", sum)
	if err := conversionWrapper(socket).convert(t.Context(), f.j); err != nil {
		t.Fatal(err)
	}
	name, shared := "chtc-job/"+f.j.image, "chtc-job/"+sifimage.LocalName(sha(data))
	if tags := f.loadedTags(); !slices.Equal(tags, []string{name, shared}) {
		t.Errorf("tags %v", tags)
	}
	runs := f.runs()
	if len(runs) != 1 {
		t.Fatalf("runs %q", runs)
	}
	f.downloadRun(runs[0])
	f.set("names", shared+"\n")
	f.set("calls", "")
	if err := conversionWrapper(socket).convert(t.Context(), f.j); err != nil || len(f.runs()) != 0 || !slices.Contains(f.calls(), "tag "+shared+" "+name) {
		t.Errorf("%v, %q", err, f.calls())
	}
	// An object whose MD5 is not the one named is not converted.
	f.set("names", "")
	other, _ := sifimage.URLName("/ospool/a.sif", "md5-"+strings.Repeat("0", 32))
	f.j.image = other
	err := conversionWrapper(socket).convert(t.Context(), f.j)
	if _, ok := errors.AsType[failure](err); !ok || !strings.Contains(err.Error(), "changed") {
		t.Errorf("%v", err)
	}
}

// TestConvertObjectWithPlugin: when the cache cannot give the object,
// HTCondor's plugin downloads it, with an environment of its own.
func TestConvertObjectWithPlugin(t *testing.T) {
	f := newFake(t)
	f.shut()
	data := image(t)
	sum, digest := md5Of(data)
	var fail atomic.Bool
	var gets atomic.Int32
	fail.Store(true)
	socket := serveObject(t, "/ospool/a.sif", data, digest, &fail, &gets)
	source := filepath.Join(t.TempDir(), "source.sif")
	if err := os.WriteFile(source, data, 0o600); err != nil {
		t.Fatal(err)
	}
	pluginDir := t.TempDir()
	script := `#!/bin/sh
env > ` + pluginDir + `/env
echo "$*" > ` + pluginDir + `/args
to=$(sed -n 's/.*LocalFileName = "\([^"]*\)".*/\1/p' "$2")
cp ` + source + ` "$to"
echo 'TransferSuccess = true' > "$4"
`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin"), []byte(script), 0o700); err != nil { //nolint:gosec // a script for the test
		t.Fatal(err)
	}
	was := plugin
	plugin = filepath.Join(pluginDir, "plugin")
	t.Cleanup(func() { plugin = was })
	t.Setenv("PELICAN_DIRECTOR_URL", "https://elsewhere.example")
	f.j.image, _ = sifimage.URLName("/ospool/a.sif", sum)
	if err := conversionWrapper(socket).convert(t.Context(), f.j); err != nil {
		t.Fatal(err)
	}
	if gets.Load() != 1 || len(f.runs()) != 1 {
		t.Fatalf("%d downloads from the cache, runs %q", gets.Load(), f.runs())
	}
	f.downloadRun(f.runs()[0])
	env, _ := os.ReadFile(filepath.Join(pluginDir, "env")) //nolint:gosec // the test's file
	var names []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(env)), "\n") {
		name, _, _ := strings.Cut(line, "=")
		if name != "PWD" && name != "SHLVL" && name != "_" && name != "OLDPWD" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"HOME", "PATH", "TMPDIR"}) {
		t.Errorf("the plugin's environment: %s", env)
	}
	if args, _ := os.ReadFile(filepath.Join(pluginDir, "args")); !strings.HasPrefix(string(args), "-infile ") { //nolint:gosec // the test's file
		t.Errorf("args %s", args)
	}
}

// TestASharedNameThatGoes: a shared name that is removed before a job's
// name is given to its image, as the starter's removal of images may do, has
// the image converted again; a tag that fails otherwise is a failure.
func TestASharedNameThatGoes(t *testing.T) {
	f := newFake(t)
	data := image(t)
	sum := sha(data)
	if err := os.WriteFile(filepath.Join(f.j.workdir, "a.sif"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	f.j.image, _ = sifimage.FileName("a.sif", sum)
	shared := "chtc-job/" + sifimage.LocalName(sum)
	f.set("names", shared+"\n")
	f.set("tag-gone", "")
	if err := conversionWrapper("").convert(t.Context(), f.j); err != nil || len(f.runs()) != 2 {
		t.Errorf("%v, runs %q", err, f.runs())
	}
	if err := os.Remove(filepath.Join(f.dir, "tag-gone")); err != nil {
		t.Fatal(err)
	}
	f.set("names", shared+"\n")
	f.set("tag-fails", "")
	f.set("calls", "")
	err := conversionWrapper("").convert(t.Context(), f.j)
	if _, ok := errors.AsType[failure](err); !ok || len(f.runs()) != 0 {
		t.Errorf("%v, runs %q", err, f.runs())
	}
}

// TestADiskThatFillsDuringTheDownload: a download through the cache that
// finds the disk full is not tried again with the plugin, and the job waits
// for room, with what the object needs.
func TestADiskThatFillsDuringTheDownload(t *testing.T) {
	f := newFake(t)
	f.shut()
	data := image(t)
	sum, digest := md5Of(data)
	var fail atomic.Bool
	var gets atomic.Int32
	socket := serveObject(t, "/ospool/b.sif", data, digest, &fail, &gets)
	pluginDir := t.TempDir()
	script := "#!/bin/sh\ntouch " + pluginDir + "/ran\necho 'TransferSuccess = true' > \"$4\"\n"
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin"), []byte(script), 0o700); err != nil { //nolint:gosec // a script for the test
		t.Fatal(err)
	}
	wasPlugin, wasFetch := plugin, fetch
	plugin = filepath.Join(pluginDir, "plugin")
	fetch = func(_ context.Context, _, _ string, w io.Writer) (sifimage.Sums, error) {
		_, _ = w.Write(data[:100])
		return sifimage.Sums{}, &os.PathError{Op: "write", Path: "a.sif", Err: syscall.ENOSPC}
	}
	t.Cleanup(func() { plugin, fetch = wasPlugin, wasFetch })
	f.j.image, _ = sifimage.URLName("/ospool/b.sif", sum)
	err := conversionWrapper(socket).convert(t.Context(), f.j)
	size := int64(len(data))
	if full, ok := errors.AsType[tooFull](err); !ok || full.need != size+sif2oci.Need(layerPerByte*size) {
		t.Errorf("%v", err)
	}
	if _, err := os.Stat(filepath.Join(pluginDir, "ran")); err == nil {
		t.Error("the plugin downloaded it")
	}
}

// TestConversionFailures: a bad image is refused, which holds the job;
// running out of memory and Docker's failures are failures; a disk too full
// says how much free space the conversion needs, the image included. Each
// container is removed, and what "docker load" took is removed again.
func TestConversionFailures(t *testing.T) {
	data := image(t)
	sifImage := int64(len(data))
	for _, c := range []struct {
		name, exit, oom, msg, inspect string
		refused, full                 bool
		says                          string
		need                          int64
	}{
		{name: "bad image", exit: "1", msg: "not a valid squashfs file system", refused: true, says: "not a valid squashfs"},
		{name: "killed", exit: "137", says: "out of memory"},
		{name: "out of memory", exit: "2", oom: "true", says: "out of memory"},
		{name: "no room", exit: "3", msg: "the disk is too full to convert the .sif image: it needs 2048 MiB, and 10 MiB are free",
			full: true, says: "it needs 2049 MiB free, with the image", need: 2048<<20 + sifImage},
		{name: "no room, not said how much", exit: "3", full: true, says: "disk is too full", need: sif2oci.Need(layerPerByte*sifImage) + sifImage},
		{name: "docker", exit: "125", msg: "daemon", says: "status 125"},
		{name: "too many inodes", inspect: fmt.Sprintf(`{"Inodes":%d}`, sif2oci.MaxInodes+1), refused: true, says: "at most"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t)
			if err := os.WriteFile(filepath.Join(f.j.workdir, "a.sif"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			f.j.image, _ = sifimage.FileName("a.sif", sha(data))
			for file, text := range map[string]string{"run-exit": c.exit, "oom": c.oom, "run-msg": c.msg, "inspect.json": c.inspect} {
				if text != "" {
					f.set(file, text)
				}
			}
			err := conversionWrapper("").convert(t.Context(), f.j)
			_, refused := errors.AsType[refusal](err)
			_, failed := errors.AsType[failure](err)
			full, tooFull := errors.AsType[tooFull](err)
			if err == nil || refused != c.refused || tooFull != c.full || failed != (!c.refused && !c.full) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%v (refused %v, too full %v)", err, refused, tooFull)
			}
			if c.full && full.need != c.need {
				t.Errorf("needs %d, not %d", full.need, c.need)
			}
			calls := f.calls()
			runs := f.runs()
			if c.inspect != "" {
				if len(runs) != 1 {
					t.Errorf("runs %q", runs)
				}
				return
			}
			if !slices.ContainsFunc(calls, func(s string) bool { return strings.HasPrefix(s, "rm -f "+conversionName) }) ||
				!slices.Contains(calls, "rmi chtc-job/"+f.j.image+" chtc-job/"+sifimage.LocalName(sha(data))) {
				t.Errorf("calls %q", calls)
			}
		})
	}
}

// TestCancelledConversion: a conversion that is stopped removes its
// container.
func TestCancelledConversion(t *testing.T) {
	f := newFake(t)
	data := image(t)
	if err := os.WriteFile(filepath.Join(f.j.workdir, "a.sif"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	f.j.image, _ = sifimage.FileName("a.sif", sha(data))
	f.set("run-sleep", "")
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	began := time.Now()
	if err := conversionWrapper("").convert(ctx, f.j); err == nil {
		t.Error("a stopped conversion succeeded")
	}
	if time.Since(began) > 15*time.Second {
		t.Errorf("stopping took %s", time.Since(began))
	}
	if !slices.ContainsFunc(f.calls(), func(s string) bool { return strings.HasPrefix(s, "rm -f "+conversionName) }) {
		t.Errorf("calls %q", f.calls())
	}
}

// TestCancelledObjectConversion: a conversion of an object that is stopped
// removes its container and its download.
func TestCancelledObjectConversion(t *testing.T) {
	f := newFake(t)
	f.shut()
	data := image(t)
	sum, digest := md5Of(data)
	var fail atomic.Bool
	var gets atomic.Int32
	socket := serveObject(t, "/ospool/a.sif", data, digest, &fail, &gets)
	f.j.image, _ = sifimage.URLName("/ospool/a.sif", sum)
	f.set("run-sleep", "")
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if err := conversionWrapper(socket).convert(ctx, f.j); err == nil {
		t.Error("a stopped conversion succeeded")
	}
	if !slices.ContainsFunc(f.calls(), func(s string) bool { return strings.HasPrefix(s, "rm -f "+conversionName) }) {
		t.Errorf("calls %q", f.calls())
	}
}

// TestStaleDownloads: what is left in downloadDir by conversions that were
// killed is removed when another object is downloaded, once it is older
// than a conversion may take.
func TestStaleDownloads(t *testing.T) {
	f := newFake(t)
	data := image(t)
	sum, digest := md5Of(data)
	var fail atomic.Bool
	var gets atomic.Int32
	socket := serveObject(t, "/ospool/a.sif", data, digest, &fail, &gets)
	f.j.image, _ = sifimage.URLName("/ospool/a.sif", sum)
	old, recent := filepath.Join(downloadDir, "old"), filepath.Join(downloadDir, "recent")
	for _, dir := range []string{old + "/image", recent + "/image"} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+"/"+downloaded, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	then := time.Now().Add(-convertTime - 2*time.Minute)
	if err := os.Chtimes(old, then, then); err != nil {
		t.Fatal(err)
	}
	if err := conversionWrapper(socket).convert(t.Context(), f.j); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(downloadDir); len(left) != 1 || left[0].Name() != "recent" {
		t.Errorf("left %v", left)
	}
}

// TestLock: one conversion of an image at a time.
func TestLock(t *testing.T) {
	was := lockDir
	lockDir = t.TempDir()
	t.Cleanup(func() { lockDir = was })
	unlock, err := lock("a")
	if err != nil {
		t.Fatal(err)
	}
	other, err := lock("b")
	if err != nil {
		t.Fatal(err)
	}
	other()
	got := make(chan struct{})
	go func() {
		u, err := lock("a")
		if err == nil {
			u()
		}
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("the same image locked twice")
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the lock was not given up")
	}
}

// TestLoad: an archive that "docker load" reads, a failure of it, and a
// write that fails after it took the archive.
func TestLoad(t *testing.T) {
	f := newFake(t)
	if err := load(t.Context(), []string{"x:1"}, func(w io.Writer) error { _, err := w.Write([]byte("archive")); return err }); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.dir, "loaded.tar")); string(b) != "archive" { //nolint:gosec // the test's file
		t.Errorf("loaded %q", b)
	}
	f.set("load-exit", "1")
	err := load(t.Context(), []string{"x:1"}, func(w io.Writer) error { _, err := w.Write([]byte("archive")); return err })
	if _, ok := errors.AsType[failure](err); !ok {
		t.Errorf("%v", err)
	}
	// What the conversion says after "docker load" failed does not make
	// the image a bad one.
	err = load(t.Context(), []string{"x:1"}, func(io.Writer) error { return refusal("the .sif image could not be converted") })
	if _, ok := errors.AsType[failure](err); !ok || !strings.Contains(err.Error(), "docker load") {
		t.Errorf("%v", err)
	}
	f.set("load-exit", "0")
	f.set("calls", "")
	err = load(t.Context(), []string{"x:1", "y:2"}, func(io.Writer) error { return refusal("no") })
	if _, ok := errors.AsType[refusal](err); !ok || !slices.Contains(f.calls(), "rmi x:1 y:2") {
		t.Errorf("%v, %q", err, f.calls())
	}
}

// TestLoadThatStops: when "docker load" stops reading, sif-image says that
// its output went away, and the conversion fails without holding the job.
func TestLoadThatStops(t *testing.T) {
	f := newFake(t)
	data := image(t)
	if err := os.WriteFile(filepath.Join(f.j.workdir, "a.sif"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	f.j.image, _ = sifimage.FileName("a.sif", sha(data))
	f.set("load-gone", "")
	var said bytes.Buffer
	w := conversionWrapper("")
	j := f.j
	err := load(t.Context(), nil, func(out io.Writer) error {
		err := w.runConversion(t.Context(), j, conversion{memory: inspectMemory, out: out,
			args: []string{"--sha256", sha(data), "--tag", "x", "--", "a.sif"}})
		if err != nil {
			said.WriteString(err.Error())
		}
		return err
	})
	if _, ok := errors.AsType[failure](err); !ok || !strings.Contains(said.String(), "was not all read") {
		t.Errorf("%v; the conversion: %s", err, said.String())
	}
}

// TestConversionCPUs: a conversion gets the job's CPU set, as many CPUs as
// its shares, or a few.
func TestConversionCPUs(t *testing.T) {
	for _, c := range []struct {
		cpuset, shares, option string
		n                      int
	}{
		{"0-3,8", "", "--cpuset-cpus=0-3,8", 5},
		{"2", "800", "--cpuset-cpus=2", 1},
		{"", "800", "--cpus=8", 8},
		{"", "50", "--cpus=1", 1},
		{"", "", "--cpus=2", 2},
		{"3-1", "", "--cpus=2", 2},
	} {
		if option, n := conversionCPUs(job{cpuset: c.cpuset, shares: c.shares}); option != c.option || n != c.n {
			t.Errorf("%q %q: %s %d", c.cpuset, c.shares, option, n)
		}
	}
	_, j, err := testWrapper(settings, nil).createCommand(t.Context(), with([]string{"--cpuset-cpus=1,2"}, starter, []string{"alpine"}))
	if err != nil || j.cpuset != "1,2" || j.shares != "100" {
		t.Errorf("%+v %v", j, err)
	}
}

// leavingID is the GlobalJobId that leavingWrapper's job has.
const leavingID = "ap1.example.org#4.0#1766340000"

// leavingWrapper is a wrapper whose job's ad gives its GlobalJobId, which
// records the jobs that wait to leave in marks, and waits 10 s to be
// evicted, counting its sleeps in slept instead of sleeping.
func leavingWrapper(marks *[]string, slept *int) wrapper {
	w := testWrapper(settings, map[string]string{htcep.Local + "/cgroup-parent": "htc-jobs.slice\n",
		sandbox + "/scratch/.job.ad": "ClusterId = 4\nGlobalJobId = \"" + leavingID + "\"\n"})
	w.leaveWait = 10 * time.Second
	w.sleep = func(context.Context, time.Duration) bool { *slept++; return true }
	w.mark = func(id string, need int64) func(bool) {
		*marks = append(*marks, fmt.Sprintf("%s %d", id, need))
		return func(keep bool) { *marks = append(*marks, fmt.Sprintf("kept %v", keep)) }
	}
	return w
}

// TestFailedConversionWaitsForAFault: a refused image is held at once; a
// conversion that failed for another reason waits, as a job does, for the
// startd to evict it over a fault of the machine, and is held if none comes.
// One that the disk is too full for waits to be evicted as well. Either is
// recorded by the job's GlobalJobId while it waits; the record of the disk
// is kept.
func TestFailedConversionWaitsForAFault(t *testing.T) {
	file, _ := sifimage.FileName("a.sif", strings.Repeat("c", 64))
	was := freeSpace
	t.Cleanup(func() { freeSpace = was })
	freeSpace = func(string) int64 { return 1 << 30 }
	for _, c := range []struct {
		name          string
		err           error
		faulty        bool
		asked, waited int
		marks         []string
	}{
		{"refused", refusal("bad"), false, 0, 0, nil},
		{"failed", failure("docker"), false, 1, 0, nil},
		{"failed, with a fault", failure("docker"), true, 11, 10, []string{leavingID + " 0", "kept false"}},
		{"too full", tooFull{need: 5 << 30, why: "the disk is too full"}, false, 0, 2, []string{fmt.Sprintf("%s %d", leavingID, 5<<30), "kept true"}},
	} {
		asked, waited := 0, 0
		var marks []string
		w := leavingWrapper(&marks, &waited)
		w.converter = func(context.Context, job) error { return c.err }
		w.fault = func(context.Context, string) string {
			asked++
			if c.faulty {
				return "the firewall is not in place"
			}
			return ""
		}
		if code := w.create(with(starter, []string{file, "./run"})); code != 1 || asked != c.asked || waited != c.waited {
			t.Errorf("%s: %d, asked %d times, waited %d", c.name, code, asked, waited)
		}
		if !slices.Equal(marks, c.marks) {
			t.Errorf("%s: marks %q", c.name, marks)
		}
	}
}

// TestRoomThatComesIsUsed: a job that waits for the disk looks for room
// every few seconds, and converts its image again when there is, with its
// record gone; after mostTries conversions it only waits.
func TestRoomThatComesIsUsed(t *testing.T) {
	file, _ := sifimage.FileName("a.sif", strings.Repeat("c", 64))
	was := freeSpace
	t.Cleanup(func() { freeSpace = was })
	need := int64(5 << 30)
	free := need - 1
	freeSpace = func(string) int64 { return free }

	var marks []string
	waited, tries := 0, 0
	w := leavingWrapper(&marks, &waited)
	w.sleep = func(context.Context, time.Duration) bool {
		waited++
		if waited == 2 {
			free = need
		}
		return true
	}
	w.fault = func(context.Context, string) string { return "" }
	w.converter = func(context.Context, job) error {
		if tries++; tries == 1 {
			return tooFull{need: need, why: "the disk is too full"}
		}
		return refusal("converted again")
	}
	if code := w.create(with(starter, []string{file, "./run"})); code != 1 || tries != 2 || waited != 2 {
		t.Errorf("%d, %d tries, waited %d", code, tries, waited)
	}
	if want := []string{fmt.Sprintf("%s %d", leavingID, need), "kept false"}; !slices.Equal(marks, want) {
		t.Errorf("marks %q", marks)
	}

	// Room that always comes, and goes again
	marks, waited, tries = nil, 0, 0
	free = need
	w = leavingWrapper(&marks, &waited)
	w.converter = func(context.Context, job) error {
		tries++
		return tooFull{need: need, why: "the disk is too full"}
	}
	if code := w.create(with(starter, []string{file, "./run"})); code != 1 || tries != mostTries || waited != 1+1+2 {
		t.Errorf("%d, %d tries, waited %d", code, tries, waited)
	}
	if n := len(marks); n != 2*mostTries || marks[n-1] != "kept true" || marks[n-3] != "kept false" {
		t.Errorf("marks %q", marks)
	}
}

// TestAnImageLargerThanTheDisk: a job whose conversion needs more free than
// the whole disk holds is refused at once, which holds it, and does not
// wait to be evicted.
func TestAnImageLargerThanTheDisk(t *testing.T) {
	file, _ := sifimage.FileName("a.sif", strings.Repeat("c", 64))
	wasFree, wasTotal := freeSpace, totalSpace
	t.Cleanup(func() { freeSpace, totalSpace = wasFree, wasTotal })
	need := int64(5 << 30)
	freeSpace = func(string) int64 { return 1 << 30 }
	for _, c := range []struct {
		total  int64
		waited int
		marks  int
	}{{need - 1, 0, 0}, {need, 2, 2}, {-1, 2, 2}} {
		totalSpace = func(string) int64 { return c.total }
		var marks []string
		waited, tries := 0, 0
		w := leavingWrapper(&marks, &waited)
		w.converter = func(context.Context, job) error {
			tries++
			return tooFull{need: need, why: "the disk is too full"}
		}
		w.fault = func(context.Context, string) string { return "" }
		if code := w.create(with(starter, []string{file, "./run"})); code != 1 || tries != 1 || waited != c.waited || len(marks) != c.marks {
			t.Errorf("a disk of %d bytes: %d, %d tries, waited %d, marks %q", c.total, code, tries, waited, marks)
		}
	}
}

// TestALeavingJobIsKnownByItsGlobalJobId: a job is recorded by the
// GlobalJobId in the ad in its directory, which must be one and name the job
// of its container; otherwise it is not recorded.
func TestALeavingJobIsKnownByItsGlobalJobId(t *testing.T) {
	j := job{name: "HTCJob4_0_slot1_1_PID12", sandbox: sandbox, workdir: sandbox + "/scratch"}
	for ad, want := range map[string]string{
		`GlobalJobId = "` + leavingID + `"`:                      leavingID,
		"globaljobid=\"ap1#4.0#1\"\nOwner = \"u\"":               "ap1#4.0#1",
		`GlobalJobId = "ap1#4.1#1766340000"`:                     "",
		`GlobalJobId = "ap1#14.0#1766340000"`:                    "",
		`GlobalJobId = "ap 1#4.0#1766340000"`:                    "",
		`GlobalJobId = "ap1,x#4.0#1766340000"`:                   "",
		`GlobalJobId = "ap1#4.0"`:                                "",
		`GlobalJobId = strcat("ap1", "#4.0#1")`:                  "",
		`GlobalJobId = "` + strings.Repeat("a", 300) + `#4.0#1"`: "",
		`Other = 1`: "",
	} {
		w := testWrapper(settings, map[string]string{sandbox + "/scratch/.job.ad": ad + "\n"})
		if got := w.globalJobIDOf(t.Context(), j); got != want {
			t.Errorf("%s: %q", ad, got)
		}
	}
	var marks []string
	waited := 0
	w := leavingWrapper(&marks, &waited)
	w.jobAd = adReading(nil)
	w.leaveFor(t.Context(), j, 1)(true)
	if marks != nil {
		t.Errorf("marked %q", marks)
	}
}

// TestADiskTooFullToDownload: an object is not downloaded if the disk has
// less free than downloading it and converting a layer of three times its
// size need.
func TestADiskTooFullToDownload(t *testing.T) {
	f := newFake(t)
	f.shut()
	data := image(t)
	sum, digest := md5Of(data)
	var fail atomic.Bool
	var gets atomic.Int32
	socket := serveObject(t, "/ospool/a.sif", data, digest, &fail, &gets)
	f.j.image, _ = sifimage.URLName("/ospool/a.sif", sum)
	need := int64(len(data)) + sif2oci.Need(3*int64(len(data)))
	was := freeSpace
	t.Cleanup(func() { freeSpace = was })
	asked := ""
	freeSpace = func(dir string) int64 { asked = dir; return need - 1 }
	err := conversionWrapper(socket).convert(t.Context(), f.j)
	if asked != downloadDir {
		t.Errorf("the room of %s was asked", asked)
	}
	if full, ok := errors.AsType[tooFull](err); !ok || full.need != need || gets.Load() != 0 {
		t.Errorf("%v, %d downloads", err, gets.Load())
	}
	freeSpace = func(string) int64 { return need }
	if err := conversionWrapper(socket).convert(t.Context(), f.j); err != nil || gets.Load() != 1 {
		t.Errorf("%v, %d downloads", err, gets.Load())
	}
}

// TestCheckConversion: self-test's check converts a file as a job's would
// be, and loads nothing.
func TestCheckConversion(t *testing.T) {
	f := newFake(t)
	if err := os.WriteFile(filepath.Join(f.j.workdir, "self-test.sif"), image(t), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := conversionWrapper("").checkConversion(t.Context(), f.j, "self-test.sif"); err != nil {
		t.Fatal(err)
	}
	if runs := f.runs(); len(runs) != 2 || !strings.HasSuffix(runs[1], "-- self-test.sif") || slices.ContainsFunc(f.calls(), func(c string) bool { return strings.HasPrefix(c, "load") }) {
		t.Errorf("calls %q", f.calls())
	}
	if err := os.WriteFile(filepath.Join(f.j.workdir, "bad.sif"), []byte("not an image at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := conversionWrapper("").checkConversion(t.Context(), f.j, "bad.sif"); err == nil {
		t.Error("a bad image converted")
	}
}

// TestLeaving: a job is leaving while it holds its record. A record of the
// disk keeps .sif jobs off for five minutes, while the disk has less free
// than it needed, and its job leaves while it holds the record and the disk
// lacks the room. A record of a fault leaves while it is held. Records of
// more than five minutes that nobody holds are removed when another is
// made.
func TestLeaving(t *testing.T) {
	was := leavingDir
	leavingDir = filepath.Join(t.TempDir(), ".leaving")
	t.Cleanup(func() { leavingDir = was })
	if full, jobs := Leaving(0, time.Now()); full || jobs != nil {
		t.Errorf("no records: %v %q", full, jobs)
	}
	doneA := markLeaving("ap1#12.3#1", 100)
	doneB := markLeaving("ap2#7.0#2", 300)
	doneC := markLeaving("ap1#9.0#3", 0)
	now := time.Now()
	check := func(what string, free int64, at time.Time, full bool, jobs string) {
		t.Helper()
		gotFull, gotJobs := Leaving(free, at)
		if gotFull != full || strings.Join(gotJobs, " ") != jobs {
			t.Errorf("%s, %d free at %s: %v %q", what, free, at.Sub(now), gotFull, gotJobs)
		}
	}
	check("held", 50, now, true, "ap1#12.3#1 ap1#9.0#3 ap2#7.0#2")
	check("held", 200, now, true, "ap1#9.0#3 ap2#7.0#2")
	check("held", 300, now, false, "ap1#9.0#3")
	check("held", 50, now.Add(10*time.Minute), false, "ap1#12.3#1 ap1#9.0#3 ap2#7.0#2")
	doneA(true)
	doneB(false)
	doneC(false)
	check("let go", 50, now, true, "")
	check("let go", 100, now, false, "")
	check("let go", 50, now.Add(10*time.Minute), false, "")
	if entries, _ := os.ReadDir(leavingDir); len(entries) != 1 || entries[0].Name() != "ap1#12.3#1" {
		t.Errorf("left %v", entries)
	}

	// Only a GlobalJobId's record, of a regular file, counts.
	for name, text := range map[string]string{"12.3": "room 100\n", "ap1#1.0#1.new": "room 100\n", "ap1#2.0#1": "room x\n",
		"ap1#3.0#1": "100\n", "ap1#4.0#1": "room -5\n"} {
		if err := os.WriteFile(filepath.Join(leavingDir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("ap1#12.3#1", filepath.Join(leavingDir, "ap1#5.0#1")); err != nil {
		t.Fatal(err)
	}
	check("others", 100, now, false, "")

	old := filepath.Join(leavingDir, "ap1#12.3#1")
	if err := os.Chtimes(old, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	held := markLeaving("ap1#8.1#4", 100)
	defer held(false)
	if err := os.Chtimes(filepath.Join(leavingDir, "ap1#8.1#4"), now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	markLeaving("ap1#8.2#5", 100)(true)
	if _, err := os.Lstat(old); err == nil {
		t.Error("an old record was left")
	}
	if _, err := os.Lstat(filepath.Join(leavingDir, "ap1#8.1#4")); err != nil {
		t.Errorf("a held record was removed: %v", err)
	}
}
