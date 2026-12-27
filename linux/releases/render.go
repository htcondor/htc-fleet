// Package releases writes the releases of the execution point from their one
// source, linux/release, and shows what changes between two releases.
//
// Four releases come from the one source. chtc-spark offers the job networks
// nat and none. With VPN it is chtc-spark-vpn, which offers vpn and none, and
// adds the vpn component, the network it drives and a broker in the
// execution point, and puts the cache on that network. With WSL it is
// chtc-wsl, or chtc-wsl-vpn, for the htc-fleet distribution on Windows: the
// owner and Windows' networks come from htc-wsl, through /run/htc-wsl, and
// there are no GPUs.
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
	"slices"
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
	JSON  *Object
	Files map[string]string
}

// Name is the release's name.
func (r *Release) Name() string { return r.JSON.str("name") }

// Build makes the release that the options name.
func Build(o Options) (*Release, error) {
	if err := o.Check(); err != nil {
		return nil, err
	}
	fill := strings.NewReplacer("@IMAGE@", o.Image, "@VERSION@", o.Version).Replace
	source, info := "release.json", "variables.info"
	if o.Mac {
		source, info = "mac.json", "mac.variables.info"
	}
	data, err := readText(filepath.Join(o.Source, source))
	if err != nil {
		return nil, err
	}
	v, err := Parse([]byte(fill(data)))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	r, ok := v.(*Object)
	if !ok {
		return nil, fmt.Errorf("%s is not an object", source)
	}
	data, err = readText(filepath.Join(o.Source, info))
	if err != nil {
		return nil, err
	}
	vars, err := Variables(fill(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", info, err)
	}
	r.Set("variables", vars)
	r.Set("epoch", IntOf(o.Epoch))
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
	out := &Release{JSON: r, Files: map[string]string{}}
	for _, c := range objects(r.list("components")) {
		texts := []string{c.str("apparmor"), c.str("seccomp")}
		if j := c.obj("docker_jobs"); j != nil {
			texts = append(texts, j.str("seccomp"))
		}
		for _, f := range objects(c.list("files")) {
			texts = append(texts, f.str("template"))
		}
		for _, t := range texts {
			name, ok := strings.CutPrefix(t, "@")
			if !ok || out.Files[name] != "" {
				continue
			}
			content, err := readText(filepath.Join(o.Source, name))
			if errors.Is(err, fs.ErrNotExist) {
				content, err = readText(filepath.Join(o.Files, name))
			}
			if err != nil {
				return nil, err
			}
			out.Files[name] = fill(content)
		}
	}
	return out, nil
}

// Bytes is release.json's content.
func (r *Release) Bytes() []byte { return append(Indented(r.JSON), '\n') }

// Typed is the release as the release package reads it, with the content of
// its files in place of their names.
func (r *Release) Typed() (*release.Release, error) {
	dec := json.NewDecoder(bytes.NewReader(r.Bytes()))
	dec.DisallowUnknownFields()
	var t release.Release
	if err := dec.Decode(&t); err != nil {
		return nil, err
	}
	include := func(s *string) {
		if name, ok := strings.CutPrefix(*s, "@"); ok {
			*s = r.Files[name]
		}
	}
	for i := range t.Components {
		c := &t.Components[i]
		include(&c.Seccomp)
		include(&c.AppArmor)
		if c.DockerJobs != nil {
			include(&c.DockerJobs.Seccomp)
		}
		for j := range c.Files {
			include(&c.Files[j].Template)
		}
	}
	return &t, nil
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
	return nil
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
	names := make([]string, 0, len(r.Files))
	for name := range r.Files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(r.Files[name]), 0o666); err != nil { //nolint:gosec // as umask allows, as any file
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "release.json"), r.Bytes(), 0o666) //nolint:gosec // as umask allows, as any file
}

// readText reads a file as Python reads one in text mode.
func readText(path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the release's own sources
	if err != nil {
		return "", err
	}
	return text(data, path)
}

// objects are the objects in list.
func objects(list []any) []*Object {
	var out []*Object
	for _, v := range list {
		if o, ok := v.(*Object); ok {
			out = append(out, o)
		}
	}
	return out
}
