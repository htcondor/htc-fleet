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
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/sifimage"
)

// A job's image is here by its own name, ours plus its LocalName, and by a
// name for each user whose job ran in it, annotated, the user and its
// LocalName. The starter runs a job in an image of its own name. It looks for
// the user's name to decide whether to download the image first, and counts
// the images that have users' names against DOCKER_IMAGE_CACHE_SIZE, removing
// the user's name and then the image's own name of those it lets go. A
// converted image also has a shared name, which the starter does not see,
// and which goes with the image's last other name.

// listFormat is how the starter lists images: by name, ID and size.
const listFormat = "{{.Repository}}:{{.Tag}} {{.ID}} {{.Size}}"

// list prints the images as the starter is to see them.
func (w wrapper) list(ctx context.Context) int {
	out, err := output(ctx, 100*time.Second, docker, "images", "--format", listFormat)
	if err != nil {
		return report(failure("docker images: " + err.Error()))
	}
	fmt.Print(w.starterView(out))
	return 0
}

// starterView is Docker's list of images, in listFormat, as the starter is
// to see it: jobs' images by the names that the starter gave them, and a
// user's name for an image only while the image's own name is here too, so
// that the starter downloads an image again when its own name is gone. A
// user's name for this machine's own image, which has no name of ours, is
// kept until the starter removes it. Other images are left out.
func (w wrapper) starterView(listing string) string {
	lines := htcep.SplitLines(listing)
	have := map[string]bool{}
	for _, line := range lines {
		name, _, _ := strings.Cut(line, " ")
		have[name] = true
	}
	var b strings.Builder
	for _, line := range lines {
		name, rest, _ := strings.Cut(line, " ")
		if isShared(name) {
			continue
		}
		if local, ok := strings.CutPrefix(name, ours); ok {
			if image, ok := htcep.ImageOf(local); ok {
				b.WriteString(image + " " + rest + "\n")
			}
			continue
		}
		user, local, ok := usersName(name)
		if !ok {
			continue
		}
		image, ok := htcep.ImageOf(local)
		if ok && (have[ours+local] || sameRepository(image, w.setting["IMAGE"])) {
			b.WriteString(annotated + user + "/" + image + " " + rest + "\n")
		}
	}
	return b.String()
}

// usersName splits a user's name for an image into the user and the image's
// LocalName.
func usersName(name string) (string, string, bool) {
	rest, ok := strings.CutPrefix(name, annotated)
	user, local, found := strings.Cut(rest, "/")
	return user, local, ok && found && user != "" && local != ""
}

// sameRepository is whether two images are in one repository.
func sameRepository(a, b string) bool {
	x, ok1 := htcep.ParseImage(a)
	y, ok2 := htcep.ParseImage(b)
	return ok1 && ok2 && x.Host == y.Host && x.Path == y.Path
}

// usersNames are the users' names, among names, for the image whose
// LocalName is local.
func usersNames(names []string, local string) []string {
	var out []string
	for _, name := range names {
		if _, l, ok := usersName(name); ok && l == local {
			out = append(out, name)
		}
	}
	return out
}

// remove removes a user's name for a job's image, or, given the image's own
// name, every user's name for it and then its own. The image's own name goes
// once no user's name for it is left, so that no user's name outlasts it and
// no image is left that the starter does not count; it stays if a user's name
// cannot be removed. A converted image's shared name goes with its last
// other name.
func (w wrapper) remove(ctx context.Context, image string) int {
	name, err := w.local(image)
	if err != nil {
		return report(err)
	}
	local, own := strings.CutPrefix(name, ours)
	if !own {
		_, local, _ = usersName(name)
	}
	code := w.removeNames(ctx, image, name, local, own)
	if sifimage.IsConverted(local) {
		dropShared(ctx)
	}
	return code
}

// removeNames is remove, for a name here and the LocalName in it; own is
// whether it is the image's own name.
func (w wrapper) removeNames(ctx context.Context, image, name, local string, own bool) int {
	names, err := w.names(ctx)
	if err != nil {
		return report(failure(err.Error()))
	}
	code := 0
	if own {
		for _, n := range usersNames(names, local) {
			removeImage(ctx, n, os.Stdout)
		}
	} else {
		code = removeImage(ctx, name, os.Stdout)
	}
	if names, err = w.names(ctx); err != nil {
		return report(failure(err.Error()))
	}
	if left := usersNames(names, local); len(left) > 0 {
		if own {
			return report(failure(fmt.Sprintf("image %s still has the name %s", image, left[0])))
		}
		return code
	}
	if own {
		return removeImage(ctx, name, os.Stdout)
	}
	if slices.Contains(names, ours+local) {
		removeImage(ctx, ours+local, io.Discard)
	}
	return code
}

// removeUnnamed removes jobs' images that no user has a name for: those that
// were downloaded for a job that then did not run. The startd prunes
// containers as it starts, before any job's image is downloaded.
func (w wrapper) removeUnnamed(ctx context.Context) {
	names, err := w.names(ctx)
	if err != nil {
		return
	}
	for _, n := range names {
		if local, ok := strings.CutPrefix(n, ours); ok && !isShared(n) && len(usersNames(names, local)) == 0 {
			removeImage(ctx, n, io.Discard)
		}
	}
	dropShared(ctx)
}

// dropShared removes the shared name of every converted image that has no
// other name, so that the image goes with the last name a job gave it.
func dropShared(ctx context.Context) {
	out, err := output(ctx, 100*time.Second, docker, "images", "--format", "{{.Repository}}:{{.Tag}} {{.ID}}")
	if err != nil {
		return
	}
	byID := map[string][]string{}
	for _, line := range htcep.SplitLines(out) {
		if name, id, ok := strings.Cut(line, " "); ok {
			byID[id] = append(byID[id], name)
		}
	}
	for _, names := range byID {
		if len(names) == 1 && isShared(names[0]) {
			removeImage(ctx, names[0], io.Discard)
		}
	}
}

// names are the names of the images here.
func (w wrapper) names(ctx context.Context) ([]string, error) {
	out, err := output(ctx, 100*time.Second, docker, "images", "--format", "{{.Repository}}:{{.Tag}}")
	return strings.Fields(out), err
}

// removeImage removes a name of an image, and gives docker's status.
func removeImage(ctx context.Context, name string, out io.Writer) int {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, docker, "rmi", name) //nolint:gosec // an image whose name is checked
	cmd.Stdout, cmd.Stderr = out, os.Stderr
	err := cmd.Run()
	if err == nil {
		return 0
	}
	if code, failed := status(err); failed && code > 0 {
		return code
	}
	return 1
}
