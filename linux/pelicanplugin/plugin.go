// Package pelicanplugin is HTCondor's plugin for osdf:// and pelican:// URLs,
// with this machine's cache in front of the federation's. The starter runs it
// under the name of the plugin that it stands for, as the job's user.
//
// If the cache does not have an object and cannot get it, the plugin goes on
// to the federation's caches. What fails all the same is downloaded again
// without the cache.
package pelicanplugin

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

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

// space is what a regular expression's \s matches in text that may have any
// character: Unicode's white space.
const space = `\t\n\v\f\r\x1c-\x1f \x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

var (
	// cached are the URLs whose objects the cache may have. The cache is
	// told an object's path, but not its federation.
	cached = regexp.MustCompile(`^(?:(?:` + anyCase("osdf") + `|` + anyCase("stash") + `):///?|` +
		anyCase("pelican://"+htcep.Federation()) + `(?::443)?/)[^` + space + `"\\]+$`)
	url    = regexp.MustCompile(anyCase("Url") + `[` + space + `]*=[` + space + `]*"((?:[^"\\]|\\.)*)"`)
	done   = regexp.MustCompile(anyCase("TransferUrl") + `[` + space + `]*=[` + space + `]*"((?:[^"\\]|\\.)*)"`)
	failed = regexp.MustCompile(anyCase("TransferSuccess") + `[` + space + `]*=[` + space + `]*` + anyCase("false"))
	parts  = regexp.MustCompile(`(?s)"(?:[^"\\]|\\.)*"|[\[\]]`)
)

// anyCase is a regular expression that matches text in any case. The dotted
// and dotless i are an i as well.
func anyCase(text string) string {
	var b strings.Builder
	for _, r := range text {
		same := []rune{r}
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			same = append(same, f)
		}
		if strings.ContainsRune("iIİı", r) {
			same = []rune("iIİı")
		}
		if len(same) == 1 {
			b.WriteString(regexp.QuoteMeta(string(r)))
			continue
		}
		b.WriteByte('[')
		for _, s := range same {
			b.WriteString(regexp.QuoteMeta(string(s)))
		}
		b.WriteByte(']')
	}
	return b.String()
}

// findAll is the first group of each match of a pattern that does not follow
// a word character.
func findAll(pattern *regexp.Regexp, text string) []string {
	var found []string
	for at := 0; at <= len(text); {
		m := pattern.FindStringSubmatchIndex(text[at:])
		if m == nil {
			break
		}
		start, end := at+m[0], at+m[1]
		if before, _ := utf8.DecodeLastRuneInString(text[:start]); start > 0 && word(before) {
			at = start + 1
			continue
		}
		group := ""
		if len(m) > 2 && m[2] >= 0 {
			group = text[at+m[2] : at+m[3]]
		}
		found = append(found, group)
		at = end
	}
	return found
}

// word is whether a character is a letter, a digit or an underscore of
// ASCII, in any case: the dotted capital I, the dotless i, the long s and the
// Kelvin sign are an I, an i, an S and a k.
func word(r rune) bool {
	switch r {
	case '_', 'İ', 'ı', 'ſ', '\u212a':
		return true
	}
	return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9'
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

// only is what a pattern finds in an ad, if it is there once.
func only(pattern *regexp.Regexp, ad string) (string, bool) {
	found := findAll(pattern, ad)
	if len(found) != 1 {
		return "", false
	}
	return found[0], true
}

func read(path string) string {
	text, _ := htcep.Read(path)
	return text
}

// answers is whether the cache takes connections.
func answers() bool {
	dialer := net.Dialer{Timeout: time.Second}
	c, err := dialer.DialContext(context.Background(), "unix", cacheSocket)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

var upper = cases.Upper(language.Und)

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
			if strings.HasPrefix(upper.String(name), c) {
				return false
			}
		}
	}
	found := ads(read(in))
	if len(found) == 0 {
		return false
	}
	for _, ad := range found {
		u, ok := only(url, ad)
		if !ok || u == "" || !cached.MatchString(u) {
			return false
		}
	}
	return answers()
}

// environment is this program's environment, each name once.
func environment() []string {
	var out []string
	seen := map[string]bool{}
	for _, e := range os.Environ() {
		name, _, ok := strings.Cut(e, "=")
		if !ok || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, e)
	}
	return out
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
	if err != nil {
		return 0, err
	}
	return 0, nil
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
	files := byURL(url, read(asked))
	ended := byURL(done, read(results))
	var finished ordered
	for _, k := range ended.keys {
		if ad := ended.values[k]; len(findAll(failed, ad)) == 0 {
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
		if err := os.WriteFile(second[asked], []byte(strings.Join(rest, "")), 0o666); err != nil { //nolint:gosec // the umask decides, as with Python's open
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
		if strings.TrimFunc(found, isSpace) != "" {
			var b strings.Builder
			for _, k := range finished.keys {
				b.WriteString(finished.values[k] + "\n")
			}
			b.WriteString(found)
			if err := os.WriteFile(results, []byte(b.String()), 0o666); err != nil { //nolint:gosec // as above
				return 0, err
			}
		}
		return code, nil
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

// isSpace is whether a character is white space.
func isSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', 0x1c, 0x1d, 0x1e, 0x1f, ' ', 0x85, 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return 0x2000 <= r && r <= 0x200a
}

// Main runs HTCondor's plugin with these arguments, through the cache if the
// downloads may come from it.
func Main(args []string) int {
	environ := environment()
	if !wanted(args, environ, answers) {
		err := syscall.Exec(plugin, append([]string{plugin}, args...), environ) //nolint:gosec // HTCondor's own plugin, with its own arguments
		fmt.Fprintf(os.Stderr, "pelican_plugin: %v\n", err)
		return 1
	}
	code, err := run(args, append(environ[:len(environ):len(environ)], "PELICAN_CLIENT_PREFERREDCACHES=unix://"+cacheSocket+",+"))
	if err == nil && code != 0 {
		code, err = again(args, environ)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "pelican_plugin: %v\n", err)
		return 1
	}
	if code < 0 {
		return 128 - code
	}
	return code
}
