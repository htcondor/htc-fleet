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

// Command htc-ep-release writes the releases of the execution point, ready
// for "htc-release sign", and shows what changes between two of them.
//
//	htc-ep-release render --image ghcr.io/owner/htc-ep@sha256:... --version 1.2 --epoch 3 [--minimum-version V] [--variant VARIANT] OUTDIR
//	htc-ep-release diff OLD NEW
//
// render writes a finished release directory. VARIANT is the name of one of
// the source's variants, such as chtc-spark-vpn, or a variant file: a path
// with a "/" or ending in .json. It is chtc-spark if not given. If VARIANT is
// a directory, named by a path with a "/", render writes each of its
// variants, NAME.json, to OUTDIR/NAME.
// --image is the image for the releases that name it, and ignored by the
// others. --minimum-version is the releases' minimum version and their
// minimum version of htc-zygote, such as v1.2.3; --version must then be of
// the same shape and at or above it. --source names the release's source and --files the image's
// files; they are linux/release and linux/files of the repository that holds
// the working directory.
//
// diff shows in Markdown what changes between two releases, for the person
// who approves the new one. Each is a release directory or a signed release.
// OLD may be "none", for the first release. Signatures are not checked.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/htcondor/htc-fleet/linux/releases"
)

const usage = `usage: htc-ep-release render [--image IMAGE] --version VERSION --epoch EPOCH [--minimum-version VERSION]
                              [--variant VARIANT] [--source DIR] [--files DIR] OUTDIR
       htc-ep-release diff OLD NEW
`

func say(w io.Writer, a ...any)                 { _, _ = fmt.Fprint(w, a...) }
func sayln(w io.Writer, a ...any)               { _, _ = fmt.Fprintln(w, a...) }
func sayf(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		say(stderr, usage)
		return 2
	}
	switch args[0] {
	case "render":
		return render(args[1:], stderr)
	case "diff":
		if len(args) != 3 {
			say(stderr, usage)
			return 1
		}
		return diff(args[1], args[2], stdout, stderr)
	}
	say(stderr, usage)
	return 2
}

func render(args []string, stderr io.Writer) int {
	o, positional, err := releases.ParseFlags(args)
	if err == nil && len(positional) != 1 {
		err = errors.New("want one OUTDIR")
	}
	if err != nil {
		sayf(stderr, "%shtc-ep-release render: error: %s\n", usage, err)
		return 2
	}
	out := positional[0]
	if o.Source == "" || o.Files == "" {
		top, err := repository()
		if err != nil {
			sayln(stderr, "htc-ep-release render:", err)
			return 1
		}
		if o.Source == "" {
			o.Source = filepath.Join(top, "linux", "release")
		}
		if o.Files == "" {
			o.Files = filepath.Join(top, "linux", "files")
		}
	}
	jobs := []struct{ variant, out string }{{o.Variant, out}}
	// A name with no / is a variant's name, even beside a directory of that name.
	if info, err := os.Stat(o.Variant); err == nil && info.IsDir() && strings.ContainsRune(o.Variant, '/') {
		paths, err := releases.VariantFiles(o.Variant)
		if err != nil {
			sayln(stderr, "htc-ep-release render:", err)
			return 1
		}
		jobs = jobs[:0]
		for _, p := range paths {
			jobs = append(jobs, struct{ variant, out string }{p, filepath.Join(out, releases.VariantName(p))})
		}
	}
	// All are made and checked before any is written.
	built := make([]*releases.Release, len(jobs))
	for i, j := range jobs {
		o.Variant = j.variant
		r, err := releases.Build(o)
		var ue *releases.UsageError
		if errors.As(err, &ue) {
			sayf(stderr, "%shtc-ep-release render: error: %s\n", usage, err)
			return 2
		}
		if err == nil {
			err = r.Validate()
		}
		if err != nil {
			sayln(stderr, "htc-ep-release render:", err)
			return 1
		}
		built[i] = r
	}
	for i, r := range built {
		if err := r.Write(jobs[i].out); err != nil {
			sayln(stderr, "htc-ep-release render:", err)
			return 1
		}
		sayf(stderr, "%s %s, epoch %d: %s\n", r.Name(), o.Version, o.Epoch, jobs[i].out)
	}
	return 0
}

// repository is the directory, the working directory or one above it, that
// has linux/release/release.json.
func repository() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "linux", "release", "release.json")); err == nil {
			return dir, nil
		}
		up := filepath.Dir(dir)
		if up == dir {
			return "", errors.New("no linux/release here or above; give --source and --files")
		}
		dir = up
	}
}

func diff(oldPath, newPath string, stdout, stderr io.Writer) int {
	old, err := releases.Load(oldPath)
	if err != nil {
		sayln(stderr, "htc-ep-release diff:", err)
		return 1
	}
	newer, err := releases.Load(newPath)
	if err != nil {
		sayln(stderr, "htc-ep-release diff:", err)
		return 1
	}
	text, err := releases.Diff(old, newer)
	if err != nil {
		sayln(stderr, err)
		return 1
	}
	if _, err := io.WriteString(stdout, text); err != nil {
		return 1
	}
	return 0
}
