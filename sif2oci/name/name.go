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

// Package name names the Docker image of a .sif file by the file's content:
//
//	PREFIX:sha256-HEX
//
// where HEX is the SHA-256 of the file's bytes and PREFIX is a repository
// that a site chooses, by default sif2oci.invalid/sif. A ".invalid" host is
// never a real registry, so no registry image has such a name. The same
// bytes always have the same name, whoever converts them.
package name

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Default is the prefix when none is given.
const Default = "sif2oci.invalid/sif"

// MaxPrefix is the longest prefix taken. Docker's names are at most 255
// characters, and HTCondor puts "htcondor.org/", and the job's user, before
// a job's image when it tags it.
const MaxPrefix = 128

// A prefix is a Docker repository whose first part is a registry host, with
// or without a port, and whose other parts are lower-case path components,
// as Docker's reference grammar has them.
var prefix = regexp.MustCompile(`^` +
	`(?:[a-z0-9]|[a-z0-9][a-z0-9-]*[a-z0-9])(?:\.(?:[a-z0-9]|[a-z0-9][a-z0-9-]*[a-z0-9]))*(?::[0-9]+)?` +
	`(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)+$`)

var sum = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Check is an error if p is not a prefix that names are made under: a
// repository, in lower case, of at most MaxPrefix characters, whose first
// part is a registry host, which has a "." or a port or is "localhost", so
// that Docker never takes it for a repository on Docker Hub.
func Check(p string) error {
	if len(p) > MaxPrefix {
		return fmt.Errorf("the image name prefix %.40q... is longer than %d characters", p, MaxPrefix)
	}
	if !prefix.MatchString(p) {
		return fmt.Errorf("the image name prefix %q is not a lower-case Docker repository, such as %s", p, Default)
	}
	host, _, _ := strings.Cut(p, "/")
	if !strings.ContainsAny(host, ".:") && host != "localhost" {
		return fmt.Errorf("the image name prefix %q does not start with a registry host, such as %s", p, Default)
	}
	return nil
}

// Of is the name, under prefix p, of the image of a .sif file whose bytes
// have the SHA-256 sum, in lower-case hexadecimal. p must pass Check.
func Of(p, sum string) string { return p + ":sha256-" + sum }

// Parse is the SHA-256 that a name made by Of under prefix p says, or false
// if image is not such a name.
func Parse(p, image string) (string, bool) {
	s, ok := strings.CutPrefix(image, p+":sha256-")
	if !ok || !sum.MatchString(s) {
		return "", false
	}
	return s, true
}

// Under is whether image is in the repository p, with any tag or digest or
// none, in any case.
func Under(p, image string) bool {
	rest, ok := strings.CutPrefix(strings.ToLower(image), strings.ToLower(p))
	return ok && (rest == "" || rest[0] == ':' || rest[0] == '@')
}

// Sum is the SHA-256 of what r reads, in lower-case hexadecimal.
func Sum(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
