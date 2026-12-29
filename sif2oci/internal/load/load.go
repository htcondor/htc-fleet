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

// Package load makes sure that Docker has the image of a .sif file, under
// the name that package name gives it: it converts the file and streams the
// archive into "docker load" only if Docker does not have that name yet.
// It runs the docker command, and so needs no Docker library.
//
// Two loads of the same file at once wait for each other on a lock file in
// Options.LockDir, where the system has flock(2); elsewhere both convert,
// and both give Docker the same image.
package load

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/htcondor/htc-fleet/sif2oci"
	"github.com/htcondor/htc-fleet/sif2oci/name"
)

// ErrDocker is the error of a docker command that failed.
var ErrDocker = errors.New("docker")

// ErrNotExpected is the error of a file whose name is not Options.Expect.
var ErrNotExpected = errors.New("the file is not the image expected")

// Options are how an image is loaded.
type Options struct {
	// Prefix is the repository that names are made under; "" is
	// name.Default.
	Prefix string
	// Tags are more names for the image.
	Tags []string
	// Expect, if not "", is the name that the file must have. When Docker
	// has an image of that name, the file is not read.
	Expect string
	// Docker is the docker command; "" is "docker", found in PATH.
	Docker string
	// LockDir is where the lock files are; "" is os.TempDir().
	LockDir string
	// DataRoot is the directory whose file system Docker keeps its images
	// on, which must have the room that sif2oci.Need gives; "" asks
	// "docker info". A directory that cannot be asked is not taken to be
	// full.
	DataRoot string
	// SameOwner is whether the file must belong to the owner of its
	// directory, as a job's files belong to the owner of its directory.
	SameOwner bool
	// Stderr is where what docker says goes; nil is io.Discard.
	Stderr io.Writer
}

func (o *Options) defaults() error {
	if o.Prefix == "" {
		o.Prefix = name.Default
	}
	if o.Docker == "" {
		o.Docker = "docker"
	}
	if o.LockDir == "" {
		o.LockDir = os.TempDir()
	}
	if o.Stderr == nil {
		o.Stderr = io.Discard
	}
	return name.Check(o.Prefix)
}

// File makes sure that Docker has the image of the .sif file at path, and
// is its name. The file must be a regular file, and the last part of its
// path may not be a symbolic link.
func File(ctx context.Context, path string, o Options) (string, error) {
	if err := o.defaults(); err != nil {
		return "", err
	}
	var unlock func()
	if o.Expect != "" {
		sum, ok := name.Parse(o.Prefix, o.Expect)
		if !ok {
			return "", fmt.Errorf("%q is not the name of an image under %s", o.Expect, o.Prefix)
		}
		unlock = lock(o.LockDir, sum, o.Stderr)
		defer unlock()
		if done, err := tagIfPresent(ctx, o, o.Expect); err != nil || done {
			return o.Expect, err
		}
	}
	f, err := open(path, o.SameOwner)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	sum, err := name.Sum(io.NewSectionReader(f, 0, st.Size()))
	if err != nil {
		return "", err
	}
	if err := sif2oci.Unchanged(f, st, st.Size()); err != nil {
		return "", err
	}
	if image := name.Of(o.Prefix, sum); o.Expect != "" && image != o.Expect {
		return "", fmt.Errorf("%w: %s is %s, not %s", ErrNotExpected, path, image, o.Expect)
	}
	if unlock == nil {
		unlock = lock(o.LockDir, sum, o.Stderr)
		defer unlock()
	}
	return hashed(ctx, f, st, sum, o)
}

// Hashed is File for a file that the caller has open, whose SHA-256 it
// found, in lower-case hexadecimal, while the file had the information
// st. The file may not change while it is converted.
func Hashed(ctx context.Context, f *os.File, st os.FileInfo, sum string, o Options) (string, error) {
	if err := o.defaults(); err != nil {
		return "", err
	}
	defer lock(o.LockDir, sum, o.Stderr)()
	return hashed(ctx, f, st, sum, o)
}

// hashed loads the image of f unless Docker has it; the caller holds the
// lock.
func hashed(ctx context.Context, f *os.File, st os.FileInfo, sum string, o Options) (string, error) {
	image := name.Of(o.Prefix, sum)
	if done, err := tagIfPresent(ctx, o, image); err != nil || done {
		return image, err
	}
	info, err := sif2oci.Inspect(f, st.Size())
	if err != nil {
		return "", err
	}
	if _, err := sif2oci.Memory(info.Inodes); err != nil {
		return "", err
	}
	room := func(int64) error { return nil }
	if dir := o.dataRoot(ctx); dir != "" {
		room = sif2oci.Room(dir)
	}
	tags := append([]string{image}, o.Tags...)
	if err := load(ctx, o, tags, func(w io.Writer) error {
		_, err := sif2oci.Write(w, f, st.Size(), sif2oci.Image{Tags: tags}, sif2oci.Options{Room: room})
		return err
	}); err != nil {
		return "", err
	}
	if err := sif2oci.Unchanged(f, st, st.Size()); err != nil {
		removeTags(o, tags)
		return "", err
	}
	return image, nil
}

// tagIfPresent gives the image the other tags if Docker has it, and says
// whether it does.
func tagIfPresent(ctx context.Context, o Options, image string) (bool, error) {
	found, err := present(ctx, o, image)
	if err != nil || !found {
		return false, err
	}
	for _, tag := range o.Tags {
		if err := docker(ctx, o, nil, "tag", image, tag); err != nil {
			return false, err
		}
	}
	return true, nil
}

// present is whether Docker has an image of this name.
func present(ctx context.Context, o Options, image string) (bool, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, o.Docker, "image", "inspect", "--format", "{{.Id}}", image) //nolint:gosec // the command its user names
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	said := strings.ToLower(stderr.String())
	if _, exited := errors.AsType[*exec.ExitError](err); exited &&
		(strings.Contains(said, "no such image") || strings.Contains(said, "image not known")) {
		return false, nil
	}
	return false, dockerError("image inspect", err, stderr.String())
}

// docker runs a docker command whose output goes to Stderr.
func docker(ctx context.Context, o Options, stdin io.Reader, args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, o.Docker, args...) //nolint:gosec // the command its user names
	cmd.Stdin = stdin
	cmd.Stdout, cmd.Stderr = outputs(o.Stderr, &stderr)
	if err := cmd.Run(); err != nil {
		return dockerError(args[0], err, stderr.String())
	}
	return nil
}

// dockerError is the error of a docker command, with the last line of what
// it said.
func dockerError(command string, err error, said string) error {
	lines := strings.Split(strings.TrimSpace(said), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		return fmt.Errorf("%w %s: %w: %.300s", ErrDocker, command, err, last)
	}
	return fmt.Errorf("%w %s: %w", ErrDocker, command, err)
}

// dataRoot is Options.DataRoot, or where "docker info" says that Docker
// keeps its images, or "".
func (o Options) dataRoot(ctx context.Context) string {
	if o.DataRoot != "" {
		return o.DataRoot
	}
	out, err := exec.CommandContext(ctx, o.Docker, "info", "--format", "{{.DockerRootDir}}").Output() //nolint:gosec // the command its user names
	if err != nil {
		return ""
	}
	if dir := strings.TrimSpace(string(out)); filepath.IsAbs(dir) {
		return dir
	}
	return ""
}

// load runs "docker load" on what write writes. If write fails after
// "docker load" took the archive, the images it named are removed. When
// "docker load" fails, its error is the error, unless write failed for
// another reason than that "docker load" stopped reading.
func load(ctx context.Context, o Options, tags []string, write func(io.Writer) error) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, o.Docker, "load", "--quiet") //nolint:gosec // the command its user names
	cmd.Stdin = r
	cmd.Stdout, cmd.Stderr = outputs(o.Stderr, &stderr)
	if err := cmd.Start(); err != nil {
		_, _ = r.Close(), w.Close()
		return dockerError("load", err, "")
	}
	_ = r.Close()
	bw := bufio.NewWriterSize(w, 1<<20)
	werr := write(bw)
	if werr == nil {
		werr = bw.Flush()
	}
	_ = w.Close()
	var lerr error
	if err := cmd.Wait(); err != nil {
		lerr = dockerError("load", err, stderr.String())
	}
	switch {
	case werr == nil:
		return lerr
	case lerr == nil:
		removeTags(o, tags)
		return werr
	case errors.Is(werr, syscall.EPIPE):
		return lerr
	}
	return fmt.Errorf("%w; %s", werr, lerr.Error())
}

// outputs are a command's standard output and error: both go to w, one
// write at a time, as the command's two streams are copied at once, and
// what it says on standard error also goes to said.
func outputs(w io.Writer, said *bytes.Buffer) (io.Writer, io.Writer) {
	one := &oneAtATime{w: w}
	return one, io.MultiWriter(one, said)
}

// oneAtATime is a writer that writes one write at a time.
type oneAtATime struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *oneAtATime) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.w.Write(p)
}

// removeTags removes images, as far as it can.
func removeTags(o Options, tags []string) {
	_ = docker(context.Background(), o, nil, append([]string{"rmi"}, tags...)...)
}
