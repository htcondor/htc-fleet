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
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"syscall"
)

// Main is "sif-image": in a job's container, as the job's user, it writes to
// standard output the archive of a .sif file in the working directory,
// after checking that the file's SHA-256 is the one given.
//
//	sif-image --sha256 HEX --tag NAME [--punch] -- FILE
func Main(args []string) int {
	if err := run(args, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "sif-image: %v\n", err)
		return 1
	}
	return 0
}

func run(args []string, stdout io.Writer) error {
	fl := flag.NewFlagSet("sif-image", flag.ContinueOnError)
	sum := fl.String("sha256", "", "the SHA-256 the file must have")
	tag := fl.String("tag", "", "the name of the image")
	punch := fl.Bool("punch", false, "give up the file's blocks as they are read")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() != 1 || !localName.MatchString(Host+"/sif:sha256-"+*sum) || *tag == "" {
		return errors.New("usage: sif-image --sha256 HEX --tag NAME [--punch] -- FILE")
	}
	file := fl.Arg(0)
	if !fileBase.MatchString(file) || file == "." || file == ".." {
		return fmt.Errorf("%q is not a file in this directory", file)
	}
	flags := os.O_RDONLY
	if *punch {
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
	sums, err := Hash(f)
	if err != nil {
		return err
	}
	if sums.SHA256 != *sum {
		return fmt.Errorf("%s does not have the SHA-256 it had", file)
	}
	opts := Options{Room: Room(".")}
	if *punch {
		opts.Punch = Punch(f)
	}
	out := bufio.NewWriterSize(stdout, 1<<20)
	if _, err := Write(out, f, sums.Size, Image{Tags: []string{*tag}, Labels: map[string]string{"edu.wisc.chtc.htc-ep.sif-sha256": *sum}}, opts); err != nil {
		return err
	}
	// Nothing else may write the file meanwhile; its change time says if
	// something did.
	after, err := f.Stat()
	if err != nil {
		return err
	}
	if !*punch && (changed(before, after) || after.Size() != sums.Size) {
		return fmt.Errorf("%s changed while it was read", file)
	}
	return out.Flush()
}
