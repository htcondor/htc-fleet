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

// Command sif2oci converts a .sif image to an archive that "docker load"
// reads.
//
//	sif2oci [-t TAG]... [-o FILE] [--punch] IMAGE.sif
//	sif2oci --inspect IMAGE.sif
//	sif2oci load [-t TAG]... [--prefix PREFIX] [--expect NAME] [--same-owner] IMAGE.sif
//
// "sif2oci load" loads the image into Docker, unless Docker has it already,
// under a name made of the SHA-256 of the file.
//
// It exits 0 on success, 1 on a failure and 2 on a usage error.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/htcondor/htc-fleet/sif2oci"
	"github.com/htcondor/htc-fleet/sif2oci/sif"
)

const help = `sif2oci converts a .sif image, as Apptainer and SingularityCE build them,
to an archive that "docker load" reads. It needs neither root nor a mount.

usage:
  sif2oci [-t TAG]... [-o FILE] [--punch] IMAGE.sif
  sif2oci --inspect IMAGE.sif
  sif2oci load [-t TAG]... [--prefix PREFIX] [--expect NAME] [--same-owner] IMAGE.sif

example:
  sif2oci -t me/img:1 img.sif | docker load

"sif2oci load --help" says more of load.

flags:
`

// tags are the names given with -t.
type tags []string

func (t *tags) String() string { return strings.Join(*t, ",") }

func (t *tags) Set(v string) error {
	if v == "" || strings.ContainsAny(v, " \t\n") {
		return fmt.Errorf("%q is not an image name", v)
	}
	*t = append(*t, v)
	return nil
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// run is the command; it is the exit status.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "load" {
		return runLoad(args[1:], stdout, stderr)
	}
	fl := flag.NewFlagSet("sif2oci", flag.ContinueOnError)
	fl.SetOutput(stderr)
	fl.Usage = func() {
		_, _ = fmt.Fprint(stderr, help)
		fl.PrintDefaults()
	}
	var names tags
	fl.Var(&names, "t", "a `TAG` for the image, such as me/img:1; may be given more than once")
	fl.Var(&names, "tag", "the same as -t `TAG`")
	output := fl.String("o", "", "write the archive to `FILE` instead of standard output")
	punch := fl.Bool("punch", false, "free the .sif file's blocks as they are converted, on Linux; the file is left full of zeros")
	inspect := fl.Bool("inspect", false, "say what the image holds and what converting it takes, and convert nothing")
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fl.NArg() != 1 || *inspect && (len(names) > 0 || *output != "" || *punch) {
		fl.Usage()
		return 2
	}
	var err error
	if *inspect {
		err = inspectImage(fl.Arg(0), stdout)
	} else {
		err = convert(fl.Arg(0), names, *output, *punch, stdout, stderr)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "sif2oci: %v\n", err)
		return 1
	}
	return 0
}

// open opens the image, which must be a regular file.
func open(path string, write bool) (*os.File, os.FileInfo, error) {
	flags := os.O_RDONLY
	if write {
		flags = os.O_RDWR
	}
	f, err := os.OpenFile(path, flags, 0) //nolint:gosec // the file its user names
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

func mib(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

// inspectImage writes what the image's descriptors and superblock say.
func inspectImage(path string, stdout io.Writer) error {
	f, st, err := open(path, false)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	part, err := sif.FindPartition(f, st.Size())
	if err != nil {
		return err
	}
	info, err := sif2oci.Inspect(f, st.Size())
	if err != nil {
		return err
	}
	arch := part.Arch
	if arch == "" {
		arch = "not given"
	}
	w := bufio.NewWriter(stdout)
	_, _ = fmt.Fprintf(w, "partition:    SquashFS at byte %d, %d bytes\n", part.Offset, part.Size)
	_, _ = fmt.Fprintf(w, "architecture: %s\n", arch)
	_, _ = fmt.Fprintf(w, "compression:  %s, blocks of %d bytes\n", info.Compression, info.BlockSize)
	_, _ = fmt.Fprintf(w, "inodes:       %d\n", info.Inodes)
	_, _ = fmt.Fprintf(w, "data size:    %d bytes (%s)\n", info.DataEnd, mib(info.DataEnd))
	memory, merr := sif2oci.Memory(info.Inodes)
	if merr == nil {
		_, _ = fmt.Fprintf(w, "memory:       %s to convert it\n", mib(memory))
		_, _ = fmt.Fprintf(w, "disk:         at least %s free for docker load\n", mib(sif2oci.Need(info.DataEnd)))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return merr
}

// notTheImage says if output is the image itself.
func notTheImage(output string, image os.FileInfo) error {
	if st, err := os.Stat(output); err == nil && os.SameFile(st, image) {
		return fmt.Errorf("%s is the image to convert", output)
	}
	return nil
}

// special is whether output is there and is not a regular file, as a FIFO,
// a device or a link such as /dev/stdout is: it is written to directly.
func special(output string) bool {
	st, err := os.Lstat(output)
	return err == nil && !st.Mode().IsRegular()
}

// openSpecial opens an output that special says is written to directly.
func openSpecial(output string, image os.FileInfo) (*os.File, error) {
	if err := notTheImage(output, image); err != nil {
		return nil, err
	}
	return os.OpenFile(output, os.O_WRONLY|os.O_TRUNC, 0) //nolint:gosec // the file its user names
}

// create makes a new file in the directory of output, to be renamed to
// output once the archive is whole, so that a failed conversion leaves a
// file that was there as it was. output may not be the image itself.
func create(output string, image os.FileInfo) (*os.File, error) {
	if err := notTheImage(output, image); err != nil {
		return nil, err
	}
	out, err := os.CreateTemp(filepath.Dir(output), "."+filepath.Base(output)+".*")
	if err != nil {
		return nil, err
	}
	if err := out.Chmod(0o644); err != nil {
		_ = out.Close()
		_ = os.Remove(out.Name())
		return nil, err
	}
	return out, nil
}

// convert writes the archive of the image to output, or to stdout.
func convert(path string, names tags, output string, punch bool, stdout, stderr io.Writer) (err error) {
	f, before, err := open(path, punch)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := sif2oci.Unchanged(f, before, before.Size()); err != nil {
		return err
	}
	var opts sif2oci.Options
	if punch {
		opts.Punch = sif2oci.Punch(f)
	}
	dest := stdout
	if output != "" && special(output) {
		var out *os.File
		if out, err = openSpecial(output, before); err != nil {
			return err
		}
		defer func() {
			if cerr := out.Close(); err == nil {
				err = cerr
			}
		}()
		dest = out
	} else if output != "" {
		var out *os.File
		if out, err = create(output, before); err != nil {
			return err
		}
		defer func() {
			if cerr := out.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				err = os.Rename(out.Name(), output)
			}
			if err != nil {
				_ = os.Remove(out.Name())
			}
		}()
		dest = out
		dir := filepath.Dir(output)
		opts.Room = func(layer int64) error {
			if free, ok := sif2oci.Free(dir); ok && free < layer+1<<20 {
				return fmt.Errorf("%w: %s has %s free, and the archive takes %s", sif2oci.ErrNoRoom, dir, mib(free), mib(layer))
			}
			return nil
		}
	}
	w := bufio.NewWriterSize(dest, 1<<20)
	res, err := sif2oci.Write(w, f, before.Size(), sif2oci.Image{Tags: names}, opts)
	if err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if res.PunchStopped != nil {
		_, _ = fmt.Fprintf(stderr, "sif2oci: %s is kept whole: its file system does not free a file's blocks (%v)\n", path, res.PunchStopped)
	}
	if !punch {
		return sif2oci.Unchanged(f, before, before.Size())
	}
	return nil
}
