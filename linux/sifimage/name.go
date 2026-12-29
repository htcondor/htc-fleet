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

// Package sifimage is htc-ep's side of converting .sif images, which
// package sif2oci does: the names of converted images, and of the .sif
// images that jobs name by an osdf:// or pelican:// URL; the Pelican cache's
// answers and downloads; and htc-ep's "sif-image" command.
package sifimage

import (
	"encoding/base32"
	"encoding/hex"
	"regexp"
	"strings"
)

// Host is the registry in the names of converted images. ".invalid" is
// never a real host, so no registry image has such a name, and the docker
// wrapper converts what it names instead of downloading it.
const Host = "htc-ep.invalid"

// Names of converted images:
//
//	htc-ep.invalid/sif:sha256-HEX         a .sif image whose bytes have this SHA-256
//	htc-ep.invalid/file/B32:sha256-HEX    the same, from the file of this name, base32, in the job's directory
//	htc-ep.invalid/url/B32:md5-HEX        the object at an OSDF path, base32, with this MD5
//
// The first is shared by every user: it says what the bytes were, and the
// image is made from them alone. The second is what a job names, so that
// the docker wrapper knows which file to convert; on this machine the image
// has both names. The third says which object the federation reported with that
// MD5; the image is made from what was downloaded from there, after its MD5
// was found to be the same. A crc32c is not enough to name an image by: it
// checks a download, and does not stand for the object's content.
var (
	localName = regexp.MustCompile(`^` + regexp.QuoteMeta(Host) + `/sif:sha256-([0-9a-f]{64})$`)
	fileName  = regexp.MustCompile(`^` + regexp.QuoteMeta(Host) + `/file/([a-z2-7]{1,160}):sha256-([0-9a-f]{64})$`)
	fileBase  = regexp.MustCompile(`^[A-Za-z0-9._~+-]{1,96}$`)
	urlName   = regexp.MustCompile(`^` + regexp.QuoteMeta(Host) + `/url/([a-z2-7]{1,160}):(md5-[0-9a-f]{32})$`)
	objPath   = regexp.MustCompile(`^(?:/[A-Za-z0-9._~+-]+)+$`)
	b32       = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
)

// MaxPath is the longest object path whose image can be named: the name, as
// HTCondor tags it for a user, must stay within Docker's 255 characters.
const MaxPath = 96

// Name is what an image name says.
type Name struct {
	SHA256   string // a local image's
	File     string // a local image's file, in the job's directory
	Path     string // an object's
	Checksum string // "md5-HEX", for an object
}

// IsConverted is whether an image is named as a converted one: it must
// never be downloaded from a registry.
func IsConverted(image string) bool {
	return strings.HasPrefix(strings.ToLower(image), strings.ToLower(Host)+"/")
}

// LocalName names the image of a .sif file by its SHA-256.
func LocalName(sha256 string) string { return Host + "/sif:sha256-" + sha256 }

// FileName names the image of a file in the job's directory by its SHA-256;
// false if the file's name is too long, or has other characters than
// letters, digits and ._~+-.
func FileName(file, sha256 string) (string, bool) {
	if !fileBase.MatchString(file) || file == "." || file == ".." {
		return "", false
	}
	name := Host + "/file/" + b32.EncodeToString([]byte(file)) + ":sha256-" + sha256
	return name, fileName.MatchString(name)
}

// URLName names the image of an object; false if the path is too long or
// not one that is named here.
func URLName(path, checksum string) (string, bool) {
	if len(path) > MaxPath || !objPath.MatchString(path) || !validPath(path) {
		return "", false
	}
	name := Host + "/url/" + b32.EncodeToString([]byte(path)) + ":" + checksum
	if !urlName.MatchString(name) {
		return "", false
	}
	return name, true
}

// Parse reads an image name made by LocalName, FileName or URLName.
func Parse(image string) (Name, bool) {
	if m := localName.FindStringSubmatch(image); m != nil {
		return Name{SHA256: m[1]}, true
	}
	if m := fileName.FindStringSubmatch(image); m != nil {
		file, err := b32.DecodeString(m[1])
		if err != nil || !fileBase.Match(file) || string(file) == "." || string(file) == ".." || b32.EncodeToString(file) != m[1] {
			return Name{}, false
		}
		return Name{SHA256: m[2], File: string(file)}, true
	}
	m := urlName.FindStringSubmatch(image)
	if m == nil {
		return Name{}, false
	}
	path, err := b32.DecodeString(m[1])
	if err != nil || len(path) > MaxPath || !objPath.Match(path) || !validPath(string(path)) || b32.EncodeToString(path) != m[1] {
		return Name{}, false
	}
	return Name{Path: string(path), Checksum: m[2]}, true
}

// validPath refuses "." and ".." as parts of a path.
func validPath(path string) bool {
	for part := range strings.SplitSeq(path[1:], "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// ObjectPath is the path of an object of the federation, from an osdf://
// URL, or a pelican:// URL of that federation, or false. Only plain paths are
// taken: no query, no escapes, no "." or ".." parts, nothing but letters,
// digits and ._~+-.
func ObjectPath(url, federation string) (string, bool) {
	var rest string
	switch {
	case strings.HasPrefix(url, "osdf:///"):
		rest = url[len("osdf://"):]
	case strings.HasPrefix(url, "osdf://"):
		rest = "/" + url[len("osdf://"):]
	case federation != "" && strings.HasPrefix(url, "pelican://"+federation+"/"):
		rest = url[len("pelican://"+federation):]
	case federation != "" && strings.HasPrefix(url, "pelican://"+federation+":443/"):
		rest = url[len("pelican://"+federation+":443"):]
	default:
		return "", false
	}
	if !objPath.MatchString(rest) || !validPath(rest) {
		return "", false
	}
	return rest, true
}

// checksum is a checksum as names have it, from the federation's Digest
// header: md5 in base64.
func checksum(digests map[string]string) (string, bool) {
	if v, ok := digests["md5"]; ok {
		if b, err := decodeBase64(v); err == nil && len(b) == 16 {
			return "md5-" + hex.EncodeToString(b), true
		}
	}
	return "", false
}
