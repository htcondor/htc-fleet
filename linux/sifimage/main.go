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
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
)

// ExitNoRoom is sif-image's exit status when the disk has no room for the
// image; other failures are 1.
const ExitNoRoom = 3

// tags are the names given with --tag.
type tags []string

func (t *tags) String() string     { return strings.Join(*t, ",") }
func (t *tags) Set(v string) error { *t = append(*t, v); return nil }

// Main is "sif-image": in a job's container, as the job's user, it writes to
// standard output the archive of a .sif file in the working directory,
// after checking that the file's SHA-256 is the one given. With --inspect
// it writes, as JSON, what the image's superblock says.
//
//	sif-image --sha256 HEX --tag NAME [--tag NAME] [--punch] -- FILE
//	sif-image --inspect -- FILE
func Main(args []string) int {
	err := run(args, os.Stdout, os.Stderr)
	if err == nil {
		return 0
	}
	fmt.Fprintf(os.Stderr, "sif-image: %v\n", err)
	if errors.Is(err, ErrNoRoom) {
		return ExitNoRoom
	}
	return 1
}

const usage = "usage: sif-image --sha256 HEX --tag NAME [--tag NAME] [--punch] -- FILE, or sif-image --inspect -- FILE"

func run(args []string, stdout, stderr io.Writer) error {
	fl := flag.NewFlagSet("sif-image", flag.ContinueOnError)
	fl.SetOutput(stderr)
	sum := fl.String("sha256", "", "the SHA-256 the file must have")
	var names tags
	fl.Var(&names, "tag", "a name of the image")
	punch := fl.Bool("punch", false, "give up the file's blocks as they are read")
	inspect := fl.Bool("inspect", false, "say what the image's superblock says")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() != 1 || !*inspect && (!localName.MatchString(Host+"/sif:sha256-"+*sum) || len(names) == 0 || slices.Contains(names, "")) {
		return errors.New(usage)
	}
	file := fl.Arg(0)
	if !fileBase.MatchString(file) || file == "." || file == ".." {
		return fmt.Errorf("%q is not a file in this directory", file)
	}
	flags := os.O_RDONLY
	if *punch && !*inspect {
		flags = os.O_RDWR
	}
	f, err := os.OpenFile(file, flags|syscall.O_NOFOLLOW, 0) //nolint:gosec // a file name without a slash, in the job's directory, as its user
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	before, err := f.Stat()
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file", file)
	}
	if *inspect {
		info, err := Inspect(f, before.Size())
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(info)
	}
	sums, err := Hash(f)
	if err != nil {
		return err
	}
	if sums.SHA256 != *sum {
		return fmt.Errorf("%s does not have the SHA-256 it had", file)
	}
	// Nothing else may write the file meanwhile; its change time and size
	// say if something did, before anything is written and at the end.
	if err := same(f, before, sums.Size); err != nil {
		return err
	}
	opts := Options{Room: Room(".")}
	if *punch {
		opts.Punch = Punch(f)
	}
	out := bufio.NewWriterSize(stdout, 1<<20)
	res, err := Write(out, f, sums.Size, Image{Tags: names, Labels: map[string]string{"edu.wisc.chtc.htc-ep.sif-sha256": *sum}}, opts)
	if err != nil {
		return err
	}
	if res.PunchStopped != nil {
		_, _ = fmt.Fprintf(stderr, "sif-image: %s is kept whole: its file system does not give up a file's blocks (%v)\n", file, res.PunchStopped)
	}
	if !*punch {
		if err := same(f, before, sums.Size); err != nil {
			return err
		}
	}
	return out.Flush()
}

// same is an error if a file changed since it was first looked at.
func same(f *os.File, before os.FileInfo, size int64) error {
	now, err := f.Stat()
	if err != nil {
		return err
	}
	if changed(before, now) || now.Size() != size {
		return fmt.Errorf("%s changed while it was read", f.Name())
	}
	return nil
}
