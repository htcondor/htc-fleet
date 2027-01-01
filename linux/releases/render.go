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

// Package releases writes the releases of the execution point from their
// source, linux/release, and shows what changes between two releases.
//
// Each release is a variant: a file such as linux/release/variants/NAME.json
// that names a base, release.json, mac.json or another variant, and the
// changes that make the release NAME of it. release.json is for Linux
// machines with Docker, and mac.json for Apple-silicon Macs with the htc-mac
// package: two processes of the package, and no image.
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
	"slices"
	"strings"

	"github.com/htcondor/htc-fleet/release"
)

// Options say which release to write, and where its sources are.
type Options struct {
	// Image is the published image, with its digest, for a release that
	// names it; a release that does not, such as chtc-mac, ignores it.
	Image   string
	Version string
	Epoch   int64
	// MinimumVersion is the release's minimum version, and its minimum
	// version of htc-zygote, or empty for none.
	MinimumVersion string
	// Variant is the variant file, or the name of one of Source's variants;
	// chtc-spark if empty.
	Variant string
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
	case o.Image != "" && !imageRE.MatchString(o.Image):
		return &UsageError{"--image must be NAME@sha256:DIGEST, with no tag"}
	case !versionRE.MatchString(o.Version) || o.Epoch < 0:
		return &UsageError{"bad --version or --epoch"}
	}
	if err := release.CheckMinimumVersion(o.MinimumVersion); err != nil {
		return &UsageError{"--minimum-version: " + err.Error()}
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
	for _, d := range []*string{&o.Source, &o.Files} {
		if *d != "" {
			*d = filepath.Clean(*d)
		}
	}
	path, err := variantPath(o.Variant, o.Source)
	if err != nil {
		return nil, err
	}
	b := &builder{o: o, visiting: map[string]bool{}}
	doc, err := b.variant(path)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	r, minZygote, err := decode(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	r.Name = VariantName(path)
	r.Epoch = int(o.Epoch)
	r.MinimumVersion, r.ZygoteMinimumVersion = o.MinimumVersion, o.MinimumVersion
	files := map[string]string{}
	err = inline(r, func(name string) (string, error) {
		if _, ok := files[name]; !ok {
			if name == "." || name == ".." || filepath.Base(name) != name {
				return "", fmt.Errorf("@%s: not a file's name", name)
			}
			content, err := b.file(name)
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
	if b.usesImage && o.Image == "" {
		return nil, &UsageError{r.Name + " names the image: --image is required"}
	}
	return &Release{Release: r, MinZygote: minZygote, Files: files}, nil
}

// file is the content of the release's file name, from the first of the
// variants' and release file's directories, the source and the image's files
// that has it.
func (b *builder) file(name string) (string, error) {
	dirs := slices.Clone(b.dirs)
	for _, dir := range []string{b.o.Source, b.o.Files} {
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range dirs {
		data, err := b.read(filepath.Join(dir, name))
		if err == nil {
			return string(data), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("@%s: in none of %s", name, strings.Join(dirs, ", "))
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
