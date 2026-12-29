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

// Command sif2oci-prepare-job is an HTCondor prepare-job hook that runs .sif
// jobs as Docker jobs.
//
//	sif2oci-prepare-job [--prefix PREFIX] [--load [--docker COMMAND]]
//
// The starter runs it as the job's user, with the job's ad on standard
// input, and merges the attributes it prints into the ad. A job whose
// DockerImage, or else ContainerImage, names a .sif file that HTCondor
// transferred into the job's directory, $_CONDOR_JOB_IWD, becomes a Docker
// job of the image PREFIX:sha256-HEX, after the file's SHA-256. Other jobs
// are left as they are: it prints nothing.
//
// Docker gets the image from "sif2oci load": the site's docker wrapper runs
// it, or, with --load, the hook does, for a job's user who may run docker.
//
// A .sif file that is not there, cannot be read or is not an image that
// sif2oci converts holds the job, through HookStatusCode and
// HookStatusMessage; so does a job that names an image under PREFIX
// itself. With --load, a failure of Docker's, or a disk too full, sends the
// job back to the queue. It exits 0 on success and on a refusal, 1 on any
// other failure, which also holds the job, and 2 on a usage error.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/htcondor/htc-fleet/sif2oci"
	"github.com/htcondor/htc-fleet/sif2oci/internal/load"
	"github.com/htcondor/htc-fleet/sif2oci/name"
)

// How the starter reads HookStatusCode: 1 to 299 hold the job, 300 and
// more send it back to the queue.
const (
	hold    = 1
	requeue = 300
)

// maxAd is the most of a job's ad that is read.
const maxAd = 64 << 20

// A refusal is why a job may not run, and what becomes of it.
type refusal struct {
	code int
	why  string
}

func (r refusal) Error() string { return r.why }

// attribute is one line of what is printed; value is a ClassAd expression.
type attribute struct{ name, value string }

// hook is how the hook is configured.
type hook struct {
	prefix string
	load   bool
	opts   load.Options
}

func main() {
	iwd := os.Getenv("_CONDOR_JOB_IWD")
	if iwd == "" {
		iwd = "."
	}
	os.Exit(run(os.Args[1:], iwd, os.Stdin, os.Stdout, os.Stderr))
}

// run is the command; it is the exit status.
func run(args []string, iwd string, stdin io.Reader, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("sif2oci-prepare-job", flag.ContinueOnError)
	fl.SetOutput(stderr)
	var h hook
	fl.StringVar(&h.prefix, "prefix", name.Default, "the `PREFIX`, a repository, that images are named in")
	fl.BoolVar(&h.load, "load", false, `run "sif2oci load" for the image, as the job's user, who must be able to run docker`)
	fl.StringVar(&h.opts.Docker, "docker", envOr("DOCKER", "docker"), "with --load, the docker `COMMAND`, which is $DOCKER if that is set")
	fl.StringVar(&h.opts.LockDir, "lock-dir", os.TempDir(), "with --load, the `DIR`ectory of the lock files that keep two loads of an image from converting it at once")
	fl.StringVar(&h.opts.DataRoot, "data-root", "", "with --load, the `DIR`ectory that Docker keeps its images in; the default asks docker info")
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fl.NArg() != 0 {
		fl.Usage()
		return 2
	}
	if err := name.Check(h.prefix); err != nil {
		_, _ = fmt.Fprintf(stderr, "sif2oci-prepare-job: %v\n", err)
		return 2
	}
	h.opts.Prefix, h.opts.Stderr = h.prefix, stderr
	text, err := io.ReadAll(io.LimitReader(stdin, maxAd+1))
	if err == nil && len(text) > maxAd {
		err = fmt.Errorf("the job's ad is longer than %d bytes", maxAd)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "sif2oci-prepare-job: %v\n", err)
		return 1
	}
	out, err := h.decide(context.Background(), parse(string(text)), iwd)
	if r, ok := errors.AsType[refusal](err); ok {
		out = []attribute{{"HookStatusCode", strconv.Itoa(r.code)}, {"HookStatusMessage", quote(r.why)}}
	} else if err != nil {
		_, _ = fmt.Fprintf(stderr, "sif2oci-prepare-job: %v\n", err)
		return 1
	}
	var b strings.Builder
	for _, a := range out {
		b.WriteString(a.name + " = " + a.value + "\n")
	}
	if _, err := io.WriteString(stdout, b.String()); err != nil {
		return 1
	}
	return 0
}

// decide is what changes in a job's ad.
func (h hook) decide(ctx context.Context, ad map[string]string, iwd string) ([]attribute, error) {
	if ad["jobuniverse"] != "5" {
		return nil, nil
	}
	image, ok := imageOf(ad)
	if !ok {
		return nil, nil
	}
	if name.Under(h.prefix, strings.TrimPrefix(image, "docker://")) {
		return nil, refusal{hold, "the job names an image under " + h.prefix + ", which only .sif images are given"}
	}
	file := imageFile(image)
	if !strings.HasSuffix(file, ".sif") {
		return nil, nil
	}
	image, err := h.name(ctx, iwd, file)
	if err != nil {
		return nil, err
	}
	return []attribute{
		{"DockerImage", quote(image)},
		{"WantDocker", "true"},
		{"WantDockerImage", "true"},
		{"WantContainer", "false"},
		{"WantSIF", "false"},
		{"WantSandboxImage", "false"},
		{"DockerPullPolicy", `""`},
	}, nil
}

// name is the name of the image of a .sif file in the job's directory,
// which, with --load, Docker then has.
func (h hook) name(ctx context.Context, iwd, file string) (string, error) {
	root, err := os.OpenRoot(iwd)
	if err != nil {
		return "", refusal{requeue, "the job's directory cannot be read"}
	}
	defer func() { _ = root.Close() }()
	// Lstat first: opening a FIFO would wait for a writer.
	st, err := root.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", refusal{hold, "the .sif image " + file + " is not in the job's directory; it must be transferred with the job"}
	}
	if err != nil {
		return "", refusal{hold, "the .sif image " + file + " cannot be read"}
	}
	if !st.Mode().IsRegular() {
		return "", refusal{hold, "the .sif image " + file + " is not a file"}
	}
	f, err := root.Open(file)
	if err != nil {
		return "", refusal{hold, "the .sif image " + file + " cannot be read"}
	}
	defer func() { _ = f.Close() }()
	if st, err = f.Stat(); err != nil || !st.Mode().IsRegular() {
		return "", refusal{hold, "the .sif image " + file + " is not a file"}
	}
	info, err := sif2oci.Inspect(f, st.Size())
	if err == nil {
		_, err = sif2oci.Memory(info.Inodes)
	}
	if err != nil {
		return "", refusal{hold, fmt.Sprintf("the .sif image %s cannot be converted: %v", file, err)}
	}
	sum, err := name.Sum(io.NewSectionReader(f, 0, st.Size()))
	if err == nil {
		err = sif2oci.Unchanged(f, st, st.Size())
	}
	if err != nil {
		return "", refusal{hold, fmt.Sprintf("the .sif image %s cannot be read: %v", file, err)}
	}
	if !h.load {
		return name.Of(h.prefix, sum), nil
	}
	image, err := load.Hashed(ctx, f, st, sum, h.opts)
	if errors.Is(err, load.ErrDocker) || errors.Is(err, sif2oci.ErrNoRoom) {
		return "", refusal{requeue, fmt.Sprintf("the .sif image %s could not be loaded: %v", file, err)}
	}
	if err != nil {
		return "", refusal{hold, fmt.Sprintf("the .sif image %s could not be converted: %v", file, err)}
	}
	return image, nil
}

var attributeName = regexp.MustCompile(`^[\p{L}\p{N}_]+$`)

// parse reads the attributes of an ad in the old ClassAd format, one
// "Name = value" a line, names in lower case, values as they are written.
func parse(text string) map[string]string {
	ad := map[string]string{}
	for line := range strings.Lines(text) {
		attr, value, ok := strings.Cut(strings.TrimRight(line, "\r\n"), " = ")
		if ok && attributeName.MatchString(attr) {
			ad[strings.ToLower(attr)] = strings.TrimSpace(value)
		}
	}
	return ad
}

// unquote is the string that a value is, in the old ClassAd format, where
// only a quote is escaped, as \"; false if the value is not a string.
func unquote(value string) (string, bool) {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return "", false
	}
	inner := value[1 : len(value)-1]
	if strings.Contains(strings.ReplaceAll(inner, `\"`, ""), `"`) {
		return "", false
	}
	return strings.ReplaceAll(inner, `\"`, `"`), true
}

// quote is a string as a value in the old ClassAd format. A control
// character, which the format cannot hold, becomes a space.
func quote(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// imageOf is the image a job names: its DockerImage, or its
// ContainerImage; false if it names none, or by an expression.
func imageOf(ad map[string]string) (string, bool) {
	for _, attr := range []string{"dockerimage", "containerimage"} {
		value, ok := ad[attr]
		if !ok || strings.EqualFold(value, "undefined") {
			continue
		}
		return unquote(value)
	}
	return "", false
}

// imageFile is the name of the file that HTCondor transferred an image to:
// the last part of the path of its URL, or of the path that it is.
func imageFile(image string) string {
	if u, err := url.Parse(image); err == nil && u.Opaque != "" {
		image = u.Opaque
	} else {
		image, _, _ = strings.Cut(image, "#")
		image, _, _ = strings.Cut(image, "?")
	}
	return image[strings.LastIndexByte(image, '/')+1:]
}

// envOr is an environment variable, or def if it is not set or is empty.
func envOr(variable, def string) string {
	if v := os.Getenv(variable); v != "" {
		return v
	}
	return def
}
