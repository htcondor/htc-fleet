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

package pelicanplugin

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/sifimage"
)

var (
	// containerImage, fullPath and wantSIF are lines of the job's ad, which
	// the starter writes in the old format. condor_submit keeps an image's
	// URL in ContainerImageFullPath and its file name in ContainerImage.
	containerImage = regexp.MustCompile(`(?im)^ContainerImage[ \t]*=[ \t]*"([^"\\\n]*)"[ \t]*$`)
	fullPath       = regexp.MustCompile(`(?im)^ContainerImageFullPath[ \t]*=[ \t]*"([^"\\\n]*)"[ \t]*$`)
	wantSIF        = regexp.MustCompile(`(?im)^WantSIF[ \t]*=[ \t]*true[ \t]*$`)

	// object asks the cache for an object's checksum; tests change it.
	object = func(path string) (sifimage.Object, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		return sifimage.Lookup(ctx, cacheSocket, path)
	}
)

// jobImage is the URL of the job's .sif image, from its ad.
func jobImage(jobAd string) string {
	if jobAd == "" {
		return ""
	}
	text := read(jobAd)
	image, ok := only(fullPath, text)
	if !ok {
		image, ok = only(containerImage, text)
	}
	if !ok || len(wantSIF.FindAllString(text, -1)) != 1 {
		return ""
	}
	return image
}

// named is whether the docker wrapper can make the Docker image of an
// object without this download: the cache gives the object's checksum.
func named(image string) bool {
	path, ok := sifimage.ObjectPath(image, htcep.Federation())
	if !ok {
		return false
	}
	o, ok := object(path)
	if !ok {
		return false
	}
	_, ok = sifimage.URLName(path, o.Checksum)
	return ok
}

// notDownloaded is the result for a URL that is left to the docker wrapper.
func notDownloaded(u string) string {
	scheme, _, _ := strings.Cut(u, ":")
	now := time.Now().Unix()
	// The URL has no quotes, backslashes or space: see cached.
	return fmt.Sprintf("[ TransferUrl = \"%s\"; TransferSuccess = true; TransferProtocol = \"%s\"; TransferType = \"download\"; "+
		"TransferTotalBytes = 0; TransferStartTime = %d; TransferEndTime = %d; NotDownloaded = true ]\n",
		u, strings.ToLower(scheme), now, now)
}

// withoutImage leaves the job's .sif image out of these downloads if the
// docker wrapper will make its Docker image from the object, which it
// downloads only if no image of that object is on this machine.
func withoutImage(args, environ []string, jobAd string) (int, error) {
	asked, results := option(args, "-infile"), option(args, "-outfile")
	image := jobImage(jobAd)
	found := ads(read(asked))
	if image == "" || !slices.ContainsFunc(found, func(ad string) bool { u, _ := only(fileURL, ad); return u == image }) || !named(image) {
		return throughCache(args, environ)
	}
	var skipped, rest []string
	for _, ad := range found {
		if u, _ := only(fileURL, ad); u == image {
			skipped = append(skipped, notDownloaded(u))
		} else {
			rest = append(rest, ad)
		}
	}
	ours := strings.Join(skipped, "")
	if len(rest) == 0 {
		return 0, os.WriteFile(results, []byte(ours), 0o666) //nolint:gosec // the umask decides, as with Python's open
	}
	second := map[string]string{asked: asked + ".image", results: results + ".image"}
	code, err := func() (int, error) {
		if err := os.WriteFile(second[asked], []byte(strings.Join(rest, "")), 0o666); err != nil { //nolint:gosec // as above
			return 0, err
		}
		changed := make([]string, len(args))
		for i, a := range args {
			changed[i] = a
			if s, ok := second[a]; ok {
				changed[i] = s
			}
		}
		code, err := throughCache(changed, environ)
		if err != nil {
			return 0, err
		}
		return code, os.WriteFile(results, []byte(ours+read(second[results])), 0o666) //nolint:gosec // as above
	}()
	for _, path := range []string{second[asked], second[results]} {
		if _, statErr := os.Stat(path); statErr == nil {
			if rmErr := os.Remove(path); rmErr != nil && err == nil {
				err = rmErr
			}
		}
	}
	return code, err
}
