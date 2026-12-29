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

// Package pelicanplugin is HTCondor's plugin for osdf:// and pelican:// URLs,
// with this machine's cache in front of the federation's. The starter runs it
// under the name of the plugin that it stands for, as the job's user.
//
// If the cache does not have an object and cannot get it, the plugin goes on
// to the federation's caches. What fails all the same is downloaded again
// without the cache.
//
// The job's .sif image is not downloaded if the cache gives its checksum:
// the docker wrapper makes the Docker image from the object, and downloads
// it only if no image of that object is on this machine.
package pelicanplugin

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// Plugin is HTCondor's own plugin.
const Plugin = "/usr/libexec/condor/pelican_plugin"

// The plugin and the cache's socket; tests change them.
var (
	plugin      = Plugin
	cacheSocket = htcep.CacheSocket
)

// choices are the prefixes of the variables by which a job makes a choice of
// its own.
var choices = []string{"PELICAN_CLIENT_PREFERREDCACHES", "PELICAN_NEAREST_CACHE", "PELICAN_FEDERATION_", "PELICAN_DIRECTOR", "PELICAN_CONFIG"}

// value is a quoted string in a ClassAd.
const value = `\s*=\s*"((?:[^"\\]|\\.)*)"`

var (
	// Each pattern matches an attribute and what is before it, which is
	// not a part of its name.
	fileURL = regexp.MustCompile(`(?i)(?:^|[^\w])Url` + value)
	done    = regexp.MustCompile(`(?i)(?:^|[^\w])TransferUrl` + value)
	failed  = regexp.MustCompile(`(?i)(?:^|[^\w])TransferSuccess\s*=\s*false`)
	parts   = regexp.MustCompile(`(?s)"(?:[^"\\]|\\.)*"|[\[\]]`)
)

// osdf is the federation of osdf:// and stash:// URLs.
const osdf = "osg-htc.org"

// cached is whether the cache may have the object of a URL, as it is written
// in a ClassAd. The cache is told an object's path, but not its federation,
// so the URL must be of the federation that the cache serves.
func cached(raw, federation string) bool {
	if !utf8.ValidString(raw) || strings.ContainsFunc(raw, func(r rune) bool {
		return r == '"' || r == '\\' || unicode.In(r, unicode.Z, unicode.C) || unicode.IsSpace(r)
	}) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || federation == "" {
		return false
	}
	switch u.Scheme {
	case "osdf", "stash":
		return strings.EqualFold(federation, osdf) && u.Port() == "" && strings.Trim(u.Host+u.Path, "/") != ""
	case "pelican":
		host, fed := strings.ToLower(u.Host), strings.ToLower(federation)
		return (host == fed || host == fed+":443") && strings.Trim(u.Path, "/") != ""
	}
	return false
}

// option is the value after an option, if the option is there once, and
// otherwise empty.
func option(args []string, name string) string {
	n, at := 0, -1
	for i, a := range args {
		if a == name {
			n++
			if at < 0 {
				at = i
			}
		}
	}
	if n != 1 || at+1 >= len(args) {
		return ""
	}
	return args[at+1]
}

// ads are the ClassAds in a text, which follow each other with or without
// space between.
func ads(text string) []string {
	var found []string
	depth, begin := 0, 0
	for _, m := range parts.FindAllStringIndex(text, -1) {
		switch text[m[0]:m[1]] {
		case "[":
			if depth == 0 {
				begin = m[0]
			}
			depth++
		case "]":
			depth--
			if depth == 0 {
				found = append(found, text[begin:m[1]])
			} else if depth < 0 {
				return nil
			}
		}
	}
	return found
}

// only is the value that a pattern finds in an ad, if it is there once.
func only(pattern *regexp.Regexp, ad string) (string, bool) {
	found := pattern.FindAllStringSubmatch(ad, -1)
	if len(found) != 1 {
		return "", false
	}
	return found[0][1], true
}

func read(path string) string {
	text, _ := os.ReadFile(path) //nolint:gosec // the files that HTCondor names
	return string(text)
}

// answers is whether the cache takes requests: whether the door answers one
// that it answers itself, rather than closing the connection, as it does
// when it has no place for it.
func answers() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var dialer net.Dialer
	c, err := dialer.DialContext(ctx, "unix", cacheSocket)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(deadline)
	}
	if _, err := io.WriteString(c, "OPTIONS * HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
		return false
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	return err == nil && strings.HasPrefix(line, "HTTP/1.1 ")
}

// wanted is whether these downloads may come from the cache.
func wanted(args, environ []string, answers func() bool) bool {
	for _, a := range args {
		if a == "-upload" {
			return false
		}
	}
	in := option(args, "-infile")
	out := option(args, "-outfile")
	if in == "" || out == "" {
		return false
	}
	for _, e := range environ {
		name, _, _ := strings.Cut(e, "=")
		for _, c := range choices {
			if strings.HasPrefix(strings.ToUpper(name), c) {
				return false
			}
		}
	}
	found := ads(read(in))
	if len(found) == 0 {
		return false
	}
	for _, ad := range found {
		u, ok := only(fileURL, ad)
		if !ok || !cached(u, htcep.Federation()) {
			return false
		}
	}
	return answers()
}

// run runs the plugin and is its exit code, negative if a signal ended it.
func run(args, environ []string) (int, error) {
	// The starter kills only this program; the plugin dies with it. The
	// signal goes when the thread that started the plugin ends.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd := exec.CommandContext(context.Background(), plugin, args...) //nolint:gosec // HTCondor's own plugin
	cmd.Env = environ
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = withParent()
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return -int(ws.Signal()), nil
		}
		return exit.ExitCode(), nil
	}
	return 0, err
}

// ordered is a map that keeps its keys in the order they were first set.
type ordered struct {
	keys   []key
	values map[key]string
}

// key is a URL, or no URL.
type key struct {
	url string
	ok  bool
}

func (o *ordered) set(k key, v string) {
	if o.values == nil {
		o.values = map[key]string{}
	}
	if _, ok := o.values[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.values[k] = v
}

func byURL(pattern *regexp.Regexp, text string) ordered {
	var o ordered
	for _, ad := range ads(text) {
		u, ok := only(pattern, ad)
		o.set(key{u, ok}, ad)
	}
	return o
}

// again downloads once more what failed, without the cache, and puts the
// results together.
func again(args, environ []string) (int, error) {
	asked := option(args, "-infile")
	results := option(args, "-outfile")
	files := byURL(fileURL, read(asked))
	ended := byURL(done, read(results))
	var finished ordered
	for _, k := range ended.keys {
		if ad := ended.values[k]; !failed.MatchString(ad) {
			finished.set(k, ad)
		}
	}
	var rest []string
	for _, k := range files.keys {
		if _, ok := finished.values[k]; !ok {
			rest = append(rest, files.values[k])
		}
	}
	if len(rest) == 0 || !sameKeys(ended, files) || len(files.keys) != len(ads(read(asked))) {
		return run(args, environ) // not understood, so all of it
	}
	second := map[string]string{asked: asked + ".again", results: results + ".again"}
	code, err := func() (int, error) {
		if err := os.WriteFile(second[asked], []byte(strings.Join(rest, "")), 0o600); err != nil {
			return 0, err
		}
		changed := make([]string, len(args))
		for i, a := range args {
			changed[i] = a
			if s, ok := second[a]; ok {
				changed[i] = s
			}
		}
		code, err := run(changed, environ)
		if err != nil {
			return 0, err
		}
		found := read(second[results])
		if strings.TrimSpace(found) != "" {
			var b strings.Builder
			for _, k := range finished.keys {
				b.WriteString(finished.values[k] + "\n")
			}
			b.WriteString(found)
			if err := os.WriteFile(results, []byte(b.String()), 0o644); err != nil { //nolint:gosec // the starter reads the results
				return 0, err
			}
		}
		return code, nil
	}()
	for _, path := range []string{second[asked], second[results]} {
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && err == nil {
			err = rmErr
		}
	}
	return code, err
}

func sameKeys(a, b ordered) bool {
	if len(a.values) != len(b.values) {
		return false
	}
	for k := range a.values {
		if _, ok := b.values[k]; !ok {
			return false
		}
	}
	return true
}

// throughCache runs HTCondor's plugin with the cache in front, and downloads
// once more what failed.
func throughCache(args, environ []string) (int, error) {
	code, err := run(args, append(environ[:len(environ):len(environ)], "PELICAN_CLIENT_PREFERREDCACHES=unix://"+cacheSocket+",+"))
	if err == nil && code != 0 {
		code, err = again(args, environ)
	}
	return code, err
}

// Main runs HTCondor's plugin with these arguments, through the cache if the
// downloads may come from it.
func Main(args []string) int {
	environ := os.Environ()
	if !wanted(args, environ, answers) {
		err := syscall.Exec(plugin, append([]string{plugin}, args...), environ) //nolint:gosec // HTCondor's own plugin, with its own arguments
		fmt.Fprintf(os.Stderr, "pelican_plugin: %v\n", err)
		return 1
	}
	code, err := withoutImage(args, environ, os.Getenv("_CONDOR_JOB_AD"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "pelican_plugin: %v\n", err)
		return 1
	}
	if code < 0 {
		return 128 - code
	}
	return code
}
