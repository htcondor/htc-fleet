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
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// maxJobAd is the most of a job's ad that is read for its
// container_target_dir.
const maxJobAd = 16 << 20

var (
	targetLine = regexp.MustCompile(`(?mi)^ContainerTargetDir[ \t]*=[ \t]*(.*?)[ \t]*$`)
	stringOnly = regexp.MustCompile(`^"((?:[^"\\]|\\.)*)"$`)
	escape     = regexp.MustCompile(`\\(.)`)
	targetPath = regexp.MustCompile(`^(?:/[A-Za-z0-9._~+-]+)+$`)
	wordChar   = regexp.MustCompile(`^[A-Za-z0-9_]`)
)

// readJobAd is the ad that the starter writes in a job's directory, or false
// if it is not a file or is larger than maxJobAd.
func readJobAd(path string) (string, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // in the job's directory, which the wrapper checked
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxJobAd+1))
	if err != nil || len(b) > maxJobAd {
		return "", false
	}
	return string(b), true
}

// targetDir is where a .sif job's container_target_dir puts its directory
// in its container, as Apptainer did, or "" if it has none. It comes from
// the ad that the starter wrote in the job's directory.
func (w wrapper) targetDir(sandbox string) (string, error) {
	ad, ok := w.jobAd(sandbox + "/.job.ad")
	if !ok {
		return "", nil
	}
	m := targetLine.FindStringSubmatch(ad)
	if m == nil || strings.EqualFold(m[1], "undefined") {
		return "", nil
	}
	s := stringOnly.FindStringSubmatch(m[1])
	if s == nil {
		return "", refusal("container_target_dir must be a string")
	}
	dir := escape.ReplaceAllString(s[1], "$1")
	if !targetAllowed(dir) {
		return "", refusef("container_target_dir %.200q is not allowed: it must be an absolute path of letters, digits "+
			"and ._~+-, outside /proc, /sys and /dev", dir)
	}
	for _, other := range []string{sandbox, filepath.Dir(w.cacheSocket)} {
		if dir == other || strings.HasPrefix(dir, other+"/") || strings.HasPrefix(other, dir+"/") {
			return "", refusef("container_target_dir %s is not allowed: it overlaps %s", dir, other)
		}
	}
	return dir, nil
}

// targetAllowed is whether a directory may be a job's container_target_dir.
func targetAllowed(dir string) bool {
	if len(dir) > 256 || !targetPath.MatchString(dir) {
		return false
	}
	for _, part := range strings.Split(dir[1:], "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	for _, kernel := range []string{"/proc", "/sys", "/dev"} {
		if dir == kernel || strings.HasPrefix(dir, kernel+"/") {
			return false
		}
	}
	return true
}

// retarget is a path, or an environment variable's value, with the job's
// directory at target: the first place that names the directory, as
// HTCondor's Singularity support does it.
func retarget(text, sandbox, target string) string {
	for i := 0; i < len(text); {
		j := strings.Index(text[i:], sandbox)
		if j < 0 {
			break
		}
		j += i
		end := j + len(sandbox)
		if !wordChar.MatchString(text[end:]) {
			return text[:j] + target + text[end:]
		}
		i = end
	}
	return text
}
