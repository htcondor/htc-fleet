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

// Package releases writes the releases of the execution point from their one
// source, linux/release, and shows what changes between two releases.
//
// Four releases come from the one source. chtc-spark offers the job networks
// nat and none. With VPN it is chtc-spark-vpn, which offers vpn and none, and
// adds the vpn component, the network it drives and a broker in the
// execution point, and puts the cache on that network. With WSL it is
// chtc-wsl, or chtc-wsl-vpn, for the htc-fleet distribution on Windows: the
// owner and Windows' networks come from htc-wsl, through /run/htc-wsl. The
// NVIDIA GPU that Windows may lend to WSL goes to jobs only where
// HTC_EP_SHARE_GPU is true, and the machine runs jobs that ask for no GPU too.
//
// With Mac it is chtc-mac, from release/mac.json, for Apple-silicon Macs with
// the htc-mac package: two processes of the package, and no image.
//
// The release's settings are declared in release/variables.info, or
// release/mac.variables.info, in the format of HTCondor's param_info.in.
package releases

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/htcondor/htc-fleet/release"
)

// Options say which release to write, and where its sources are.
type Options struct {
	Image   string // the published image, with its digest; not for Mac
	Version string
	Epoch   int64
	VPN     bool
	WSL     bool
	Mac     bool
	// Source is the release's source, linux/release. Files is the image's
	// files, linux/files, of which a release may name one too.
	Source, Files string
}

// UsageError is an error in the options.
type UsageError struct{ msg string }

func (e *UsageError) Error() string { return e.msg }

var (
	imageRE   = regexp.MustCompile(`^[a-z0-9][A-Za-z0-9._:/-]*@sha256:[0-9a-f]{64}$`)
	versionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
)

// Check reports whether the options name a release.
func (o *Options) Check() error {
	switch {
	case o.Mac && (o.Image != "" || o.VPN || o.WSL):
		return &UsageError{"--mac takes no --image, --vpn or --wsl"}
	case !o.Mac && o.Image == "":
		return &UsageError{"--image is required"}
	case !o.Mac && !imageRE.MatchString(o.Image):
		return &UsageError{"--image must be NAME@sha256:DIGEST, with no tag"}
	case !versionRE.MatchString(o.Version) || o.Epoch < 0:
		return &UsageError{"bad --version or --epoch"}
	}
	return nil
}

// Release is a release as it is written: release.json, and the files beside
// it that it names as "@name".
type Release struct {
	Release *release.Release
	// MinZygote is the oldest htc-zygote that runs the release, which
	// htc-release sign signs beside it rather than in it.
	MinZygote string
	Files     map[string]string
}

// Name is the release's name.
func (r *Release) Name() string { return r.Release.Name }

// Build makes the release that the options name.
func Build(o Options) (*Release, error) {
	if err := o.Check(); err != nil {
		return nil, err
	}
	fill := strings.NewReplacer("@IMAGE@", o.Image, "@VERSION@", o.Version).Replace
	read := func(dir, name string) (string, error) {
		data, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // the release's own sources
		return fill(string(data)), err
	}
	source, info := "release.json", "variables.info"
	if o.Mac {
		source, info = "mac.json", "mac.variables.info"
	}
	data, err := read(o.Source, source)
	if err != nil {
		return nil, err
	}
	r, minZygote, err := decode([]byte(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	if data, err = read(o.Source, info); err != nil {
		return nil, err
	}
	if r.Variables, err = Variables(data); err != nil {
		return nil, fmt.Errorf("%s: %w", info, err)
	}
	r.Epoch = int(o.Epoch)
	if o.WSL {
		if err := addWSL(r); err != nil {
			return nil, err
		}
	}
	if o.VPN {
		if err := addVPN(r); err != nil {
			return nil, err
		}
	}
	files := map[string]string{}
	err = inline(r, func(name string) (string, error) {
		if _, ok := files[name]; !ok {
			content, err := read(o.Source, name)
			if errors.Is(err, fs.ErrNotExist) {
				content, err = read(o.Files, name)
			}
			if err != nil {
				return "", err
			}
			files[name] = content
		}
		return "@" + name, nil
	})
	if err != nil {
		return nil, err
	}
	return &Release{Release: r, MinZygote: minZygote, Files: files}, nil
}

// written is release.json: the release, and the oldest htc-zygote that runs
// it.
type written struct {
	*release.Release
	MinZygote string `json:"min_zygote,omitempty"`
}

// decode reads release.json, refusing fields that htc-release does not know.
func decode(data []byte) (*release.Release, string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	w := written{Release: &release.Release{}}
	if err := dec.Decode(&w); err != nil {
		return nil, "", err
	}
	return w.Release, w.MinZygote, nil
}

// inline replaces each "@name" that the release's components give for a
// profile or a file's template with what text returns for name.
func inline(r *release.Release, text func(name string) (string, error)) error {
	var errs []error
	include := func(s *string) {
		if name, ok := strings.CutPrefix(*s, "@"); ok {
			var err error
			*s, err = text(name)
			errs = append(errs, err)
		}
	}
	for i := range r.Components {
		c := &r.Components[i]
		include(&c.AppArmor)
		include(&c.Seccomp)
		if c.DockerJobs != nil {
			include(&c.DockerJobs.Seccomp)
		}
		for j := range c.Files {
			include(&c.Files[j].Template)
		}
	}
	return errors.Join(errs...)
}

// Bytes is release.json's content.
func (r *Release) Bytes() []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(written{r.Release, r.MinZygote}); err != nil {
		panic(err) // a release.Release always encodes
	}
	return b.Bytes()
}

// Typed is the release as the release package reads it, with the content of
// its files in place of their names.
func (r *Release) Typed() (*release.Release, error) {
	t, _, err := decode(r.Bytes())
	if err != nil {
		return nil, err
	}
	return t, inline(t, func(name string) (string, error) { return r.Files[name], nil })
}

// Validate reports whether the release is well formed, as htc-release check
// finds it.
func (r *Release) Validate() error {
	t, err := r.Typed()
	if err != nil {
		return err
	}
	if err := t.Validate(); err != nil {
		return fmt.Errorf("the release is not well formed: %w", err)
	}
	return release.CheckMinZygote(t, r.MinZygote)
}

// Write makes the directory dir, which must not exist yet, and writes the
// release into it. If a file cannot be written, dir is removed again.
func (r *Release) Write(dir string) (err error) {
	if err := os.MkdirAll(filepath.Dir(dir), 0o777); err != nil { //nolint:gosec // as umask allows, as any directory
		return err
	}
	if err := os.Mkdir(dir, 0o777); err != nil { //nolint:gosec // as umask allows, as any directory
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir) //nolint:errcheck // the error that matters is err
		}
	}()
	for name, content := range r.Files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o666); err != nil { //nolint:gosec // as umask allows, as any file
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "release.json"), r.Bytes(), 0o666) //nolint:gosec // as umask allows, as any file
}
