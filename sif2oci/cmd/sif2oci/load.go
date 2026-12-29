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
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/htcondor/htc-fleet/sif2oci/internal/load"
	"github.com/htcondor/htc-fleet/sif2oci/name"
)

const loadHelp = `sif2oci load makes sure that Docker has the image of a .sif file. It names
the image PREFIX:sha256-HEX, after the SHA-256 of the file, asks Docker
whether it has that image, and converts the file into "docker load" only if
it does not. It prints the name.

usage:
  sif2oci load [-t TAG]... [--prefix PREFIX] [--expect NAME] [--same-owner] IMAGE.sif

example:
  docker run --rm "$(sif2oci load img.sif)" python3 --version

flags:
`

// runLoad is the load command; it is the exit status.
func runLoad(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("sif2oci load", flag.ContinueOnError)
	fl.SetOutput(stderr)
	fl.Usage = func() {
		_, _ = fmt.Fprint(stderr, loadHelp)
		fl.PrintDefaults()
	}
	var o load.Options
	var names tags
	fl.Var(&names, "t", "another `TAG` for the image, such as me/img:1; may be given more than once")
	fl.Var(&names, "tag", "the same as -t `TAG`")
	fl.StringVar(&o.Prefix, "prefix", name.Default, "the `PREFIX`, a repository, that the image is named in")
	fl.StringVar(&o.Expect, "expect", "", "load the image only if it is `NAME`; if Docker has NAME, the file is not read")
	fl.StringVar(&o.Docker, "docker", envOr("DOCKER", "docker"), "the docker `COMMAND`, which is $DOCKER if that is set")
	fl.StringVar(&o.LockDir, "lock-dir", os.TempDir(), "the `DIR`ectory of the lock files that keep two loads of an image from converting it at once")
	fl.BoolVar(&o.SameOwner, "same-owner", false, "load the file only if it belongs to the owner of its directory (Linux and macOS)")
	fl.StringVar(&o.DataRoot, "data-root", "", "the `DIR`ectory that Docker keeps its images in, which must have room for the image; the default asks docker info")
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fl.NArg() != 1 {
		fl.Usage()
		return 2
	}
	if err := name.Check(o.Prefix); err != nil {
		_, _ = fmt.Fprintf(stderr, "sif2oci: %v\n", err)
		return 2
	}
	o.Tags, o.Stderr = names, stderr
	image, err := load.File(context.Background(), fl.Arg(0), o)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "sif2oci: %v\n", err)
		return 1
	}
	if _, err := fmt.Fprintln(stdout, image); err != nil {
		return 1
	}
	return 0
}

// envOr is an environment variable, or def if it is not set or is empty.
func envOr(variable, def string) string {
	if v := os.Getenv(variable); v != "" {
		return v
	}
	return def
}
