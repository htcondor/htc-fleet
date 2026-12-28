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
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/htcondor/htc-fleet/sif2oci"
)

// sif-image's exit statuses, other than 0 and 1 for any other failure
const (
	// ExitNoRoom is when the disk has no room for the image
	// (sif2oci.ErrNoRoom).
	ExitNoRoom = 3
	// ExitNoOutput is when standard output cannot be written, as when
	// what reads it has gone.
	ExitNoOutput = 4
)

// output is standard output, and the first error in writing it.
type output struct {
	w   io.Writer
	err error
}

func (o *output) Write(b []byte) (int, error) {
	n, err := o.w.Write(b)
	if err != nil && o.err == nil {
		o.err = err
	}
	return n, err
}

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
	// A write to a closed pipe is an error, not a signal.
	signal.Ignore(syscall.SIGPIPE)
	out := &output{w: os.Stdout}
	err := run(args, out, os.Stderr)
	if err == nil {
		return 0
	}
	fmt.Fprintf(os.Stderr, "sif-image: %v\n", err)
	switch {
	case out.err != nil:
		return ExitNoOutput
	case errors.Is(err, sif2oci.ErrNoRoom):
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
		info, err := sif2oci.Inspect(f, before.Size())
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
	if err := sif2oci.Unchanged(f, before, sums.Size); err != nil {
		return err
	}
	opts := sif2oci.Options{Room: sif2oci.Room(".")}
	if *punch {
		opts.Punch = sif2oci.Punch(f)
	}
	out := bufio.NewWriterSize(stdout, 1<<20)
	res, err := sif2oci.Write(out, f, sums.Size, sif2oci.Image{Tags: names, Labels: map[string]string{"edu.wisc.chtc.htc-ep.sif-sha256": *sum}}, opts)
	if err != nil {
		return err
	}
	if res.PunchStopped != nil {
		_, _ = fmt.Fprintf(stderr, "sif-image: %s is kept whole: its file system does not give up a file's blocks (%v)\n", file, res.PunchStopped)
	}
	if !*punch {
		if err := sif2oci.Unchanged(f, before, sums.Size); err != nil {
			return err
		}
	}
	return out.Flush()
}
