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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/sifimage"
)

// tagAndDigest is the tag of a reference that also has a digest. skopeo
// takes a tag or a digest, not both.
var tagAndDigest = regexp.MustCompile(`:[^:/@]+@`)

// downloads is where an image is kept while it is downloaded.
var downloads = htcep.Execute

// pull downloads an image here and hands it to Docker.
func (w wrapper) pull(ctx context.Context, image string) int {
	name, err := w.jobsImage(image)
	if err != nil {
		return report(err)
	}
	if sifimage.IsConverted(image) {
		return 0 // converted when its container is created, which names its file
	}
	ref, ok := htcep.ParseImage(image)
	if !ok {
		return report(failure(fmt.Sprintf("%q is not the name of an image", image)))
	}
	own := image == w.setting["IMAGE"]
	// An image named by its digest has a name here that only a download by
	// that digest gives: skopeo checks the digest, and translate tags no
	// image with a job's image's own name.
	if own || ref.Digest != "" {
		found, err := present(ctx, name)
		if ctx.Err() != nil {
			return 1
		}
		if err != nil {
			return report(failure(err.Error()))
		}
		if found {
			return 0
		}
	}
	if own {
		return report(refusal("this machine's own image is missing"))
	}
	began := time.Now()
	source := tagAndDigest.ReplaceAllString(image, "@")
	folder, err := os.MkdirTemp(downloads, ".image-")
	if err != nil {
		return report(failure(err.Error()))
	}
	defer func() { _ = os.RemoveAll(folder) }()
	env := []string{"TMPDIR=" + folder, "HOME=" + folder}
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "TMPDIR=") && !strings.HasPrefix(v, "HOME=") {
			env = append(env, v)
		}
	}
	copied := inherit(exec.CommandContext(ctx, "skopeo", "copy", "--quiet", "--retry-times=2", "docker://"+source, //nolint:gosec // an image whose name is checked
		"docker-archive:"+folder+"/image:"+name))
	copied.Env = env
	err = copied.Run()
	if err == nil {
		err = inherit(exec.CommandContext(ctx, docker, "load", "--quiet", "--input", folder+"/image")).Run() //nolint:gosec // a fixed command
	}
	if ctx.Err() != nil {
		return 1
	}
	if code, failed := status(err); failed {
		htcep.Log("ContainerLog", fmt.Sprintf("image %s could not be downloaded", image))
		if code == 0 {
			code = 1
		}
		return code
	}
	if err != nil {
		return report(failure(err.Error()))
	}
	htcep.Log("ContainerLog", fmt.Sprintf("image %s downloaded in %.0f s", image, time.Since(began).Seconds()))
	return 0
}

// present is whether Docker has an image.
func present(ctx context.Context, image string) (bool, error) {
	err := exec.CommandContext(ctx, docker, "image", "inspect", "-f", "ok", image).Run() //nolint:gosec // an image whose name is checked
	if _, failed := status(err); failed {
		return false, nil
	}
	return err == nil, err
}

// status is the status a command ended with, as a negative signal number if
// it was killed, and whether it ran and failed.
func status(err error) (int, bool) {
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return 0, false
	}
	if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal()), true
	}
	return exit.ExitCode(), true
}

// inherit gives a command this program's standard input and output.
func inherit(cmd *exec.Cmd) *exec.Cmd {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd
}
