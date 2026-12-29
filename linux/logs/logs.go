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

// Package logs copies HTCondor's logs to standard output, with the daemon's
// name on each line.
//
// The daemons write files and never wait for this. What a job was given or
// wrote, and who sent it, is left out: the lines go to the fleet, where the
// machine's owner and the fleet's staff read them to see what HTCondor does
// here. Rather than know each message that may carry a job's data, every line
// loses what such data looks like: from a word that starts a command line or
// an environment to the end of the line, user names and anything@anywhere,
// the values of owners and users, URLs past their scheme, paths but those of
// HTCondor and this image, text in single quotes, and values whose names say
// they are secret. What is left of a message is HTCondor's own words, numbers
// and addresses. A word of the job's that looks like none of these, such as a
// file's name without a path or quotes, is still shown.
//
// The starter's lines are its own only if they start with the time and its
// process ID. Others are the rest of a message with a line break in it and
// are left out, and the lines read with them are marked, as the job may have
// written them.
package logs

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// names are the daemons' names, by the names of their logs.
var names = map[string]string{
	"MasterLog": "master", "StartLog": "startd", "StarterLog": "starter", "SharedPortLog": "shared_port",
	"CcbLog": "ccb", "ContainerLog": "container", "PolicyLog": "policy", "MemoryLog": "memory",
}

// started is there once this program has shown what the logs had.
var started = filepath.Join(htcep.Local, "logs-started")

const (
	perMinute = 300 // lines from one file
	longest   = 600
)

var (
	// stamp starts each line of HTCondor's daemons, and of this image's
	// programs; daemonLine, each line of the starter's own.
	stamp      = regexp.MustCompile(`^[0-9]{2}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} (\(pid:[0-9]+\) )?`)
	daemonLine = regexp.MustCompile(`^[0-9]{2}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} \(pid:[0-9]+\) `)
	// starterStarts is the line a starter writes as it starts.
	starterStarts = regexp.MustCompile(`^[0-9]{2}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} \(pid:[0-9]+\) ` +
		`\*\* \S+ \(CONDOR_STARTER\) STARTING UP$`)
	noise = regexp.MustCompile(`STARTD_CRON job OWNER started|FILETRANSFER: (protocol|no test url|.* output:$)` +
		`|checking for job environment vars`)
	// The docker wrapper's command line, and what a job was given or runs,
	// to the end of the line
	docker   = regexp.MustCompile(regexp.QuoteMeta(htcep.Lib+"/docker") + `\b.*`)
	keywords = regexp.MustCompile(`(?i)(^|[^\w/.-])(arguments|args|argv|environment|env|exec|executable|cmd|precmd|postcmd)\b.*`)
	bearer   = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[^\s'",;]+`)
	token    = regexp.MustCompile(`eyJ[\p{L}\p{N}_.-]{20,}`)
	address  = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*)://[^\s'"<>]*`)
	secret   = regexp.MustCompile(`(?i)([\w.-]*?(?:token|secret|password|passwd|pwd|key|credential|signature|cookie|auth|authorization)` +
		`(?:_?id)?)(\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&]+)`)
	flag     = regexp.MustCompile(`(?i)(\s--?[\w-]*(?:token|secret|password|passwd|key|credential))\s+[^\s-]\S*`)
	identity = regexp.MustCompile(`[^\s@'"<>(),;=:]+@[^\s'"<>(),;]+`)
	user     = regexp.MustCompile(`(?i)\b(owner|user|username)(\s+is\s+|\s*[=:]\s*|\s+as\s+)("[^"]*"|'[^']*'|[^\s,;)]+)`)
	userSays = regexp.MustCompile(`(?i)\b(owner|user|username)(\s+)("[^"]*"|'[^']*')`)
	slashed  = regexp.MustCompile(`[^\s'"<>=,;()\[\]{}]*/[^\s'"<>,;()\[\]{}]*`)
	// Words with a slash in them that are not paths: numbers and dates, short
	// ones such as N/A and MB/s, a URL's scheme, and a slot's state and
	// activity.
	notPath = regexp.MustCompile(`^([0-9.:/-]+|[A-Za-z]{1,3}/[A-Za-z]{1,3}[.,:]?|[A-Za-z][A-Za-z0-9+.-]*://\.\.\.[.,:]?|` +
		`(Owner|Unclaimed|Matched|Claimed|Preempting|Backfill|Drained)/(Idle|Busy|Retiring|Vacating|Killing|Benchmarking|Suspended)[.,:]?)$`)
	unprintable = regexp.MustCompile(`[^\x20-\x7e]`)
)

// ours are the directories of HTCondor and of this image, whose paths are
// shown, and the starts of the names of HTCondor's programs. A job's sandbox
// is not one.
var ours = []string{htcep.Lib, htcep.Shared, htcep.Local, htcep.Logs, "/etc/condor", "/usr/share/condor", "/usr/libexec/condor",
	"/var/lib/condor", "/var/lock/condor", "/run/condor", "/var/run/condor", "/run/htc-ccb", "/usr/sbin/condor_", "/usr/bin/condor_",
	"/usr/local/bin/htc-ccb"}

// path is a word with a slash in it as it may be shown.
func path(word string) string {
	if notPath.MatchString(word) {
		return word
	}
	if !strings.Contains(word, "/..") {
		for _, dir := range ours {
			if rest, ok := strings.CutPrefix(word, dir); ok && (rest == "" || rest[0] == '/' || strings.HasSuffix(dir, "_")) {
				return word
			}
		}
	}
	return "(path)"
}

// quoted is text with what is in single quotes left out: a quote at the start
// or after a space, bracket, '=', ':' or ',', to the next quote if that is at
// the end or before a space, bracket or punctuation.
func quoted(text string) string {
	var b strings.Builder
	shown := 0
	for i := 0; i < len(text); i++ {
		if text[i] != '\'' || (i > 0 && !strings.ContainsRune(" \t\n\f\r([=:,", rune(text[i-1]))) {
			continue
		}
		j := strings.IndexByte(text[i+1:], '\'') + i + 1
		if j == i || (j+1 < len(text) && !strings.ContainsRune(" \t\n\f\r)],.;:!?", rune(text[j+1]))) {
			continue
		}
		b.WriteString(text[shown:i])
		b.WriteString("'...'")
		shown, i = j+1, j
	}
	return b.String() + text[shown:]
}

// Clean is a line as it may be shown, or "" if none of it may.
func Clean(name, line string) string {
	line = strings.ToValidUTF8(line, "\uFFFD")
	if name == "starter" && !daemonLine.MatchString(line) {
		return "" // the rest of something with a line break in it
	}
	if noise.MatchString(line) {
		return ""
	}
	head := stamp.FindString(line)
	rest := line[len(head):]
	rest = docker.ReplaceAllLiteralString(rest, "docker ...")
	rest = keywords.ReplaceAllString(rest, "$1$2 ...")
	rest = bearer.ReplaceAllString(rest, "$1 (secret)")
	rest = token.ReplaceAllString(rest, "(token)")
	rest = address.ReplaceAllString(rest, "${1}://...")
	rest = secret.ReplaceAllString(rest, "$1$2(secret)")
	rest = flag.ReplaceAllString(rest, "$1 (secret)")
	rest = user.ReplaceAllString(rest, "$1$2(user)")
	rest = userSays.ReplaceAllString(rest, "$1$2(user)")
	rest = identity.ReplaceAllLiteralString(rest, "(user)")
	rest = slashed.ReplaceAllStringFunc(rest, path)
	rest = quoted(rest)
	line = unprintable.ReplaceAllString(head+rest, "?")
	if len(line) > longest {
		line = line[:longest]
	}
	return strings.TrimRight(line, " ")
}

// A Follower is one log file, followed through its rotation to another name.
type Follower struct {
	path   string
	file   *os.File
	rest   []byte
	name   string // the daemon's
	broken bool   // whether a line without the starter's stamp has been read
	label  string // what each line shown starts with
	minute int64
	count  int
}

// NewFollower follows a log from its start, or from its end.
func NewFollower(path string, atEnd bool) *Follower {
	base, slot, _ := strings.Cut(filepath.Base(path), ".")
	name, ok := names[base]
	if !ok {
		name = base
	}
	f := &Follower{path: path, name: name, label: name}
	if slot != "" {
		f.label = name + " " + slot
	}
	f.open(atEnd)
	return f
}

func (f *Follower) open(atEnd bool) {
	file, err := os.Open(f.path) //nolint:gosec // one of HTCondor's logs
	if err != nil {
		f.file = nil
		return
	}
	if atEnd {
		if _, err := file.Seek(0, io.SeekEnd); err != nil {
			_ = file.Close()
			f.file = nil
			return
		}
	}
	f.file = file
}

// Close lets go of the file.
func (f *Follower) Close() {
	if f.file != nil {
		_ = f.file.Close()
		f.file = nil
	}
}

func (f *Follower) read() []string {
	more, _ := io.ReadAll(f.file)
	lines := strings.Split(string(append(f.rest, more...)), "\n")
	f.rest = []byte(lines[len(lines)-1])
	return lines[:len(lines)-1]
}

// Lines are what has been written since the last call, as written.
func (f *Follower) Lines() []string {
	if f.file == nil {
		f.open(false)
		if f.file == nil {
			return nil
		}
	}
	moved := false
	if now, err := os.Stat(f.path); err == nil {
		if was, err := f.file.Stat(); err == nil {
			moved = !os.SameFile(now, was)
		}
	}
	found := f.read() // after looking, so that nothing is left in a file that has moved
	if moved {
		f.Close()
		f.rest = nil
		f.open(false)
		if f.file != nil {
			found = append(found, f.read()...)
		}
	}
	return found
}

// Show writes what may be shown of the new lines, no more than perMinute of
// them in a minute of the clock, which counts seconds.
//
// In the starter's log, the lines read after the rest of a message with a line
// break in it are marked, as the job may have written them, until a starter
// starts again.
func (f *Follower) Show(w io.Writer, clock func() float64) error {
	for _, raw := range f.Lines() {
		if f.name == "starter" {
			if !daemonLine.MatchString(raw) {
				f.broken = true
			} else if starterStarts.MatchString(raw) {
				f.broken = false
			}
		}
		line := Clean(f.name, raw)
		if line == "" {
			continue
		}
		if f.broken {
			line = "(after a line break) " + line
		}
		minute := int64(math.Floor(clock() / 60))
		if minute != f.minute {
			if f.count > perMinute {
				if _, err := fmt.Fprintf(w, "%s: (%d lines left out)\n", f.label, f.count-perMinute); err != nil {
					return err
				}
			}
			f.minute, f.count = minute, 0
		}
		f.count++
		if f.count <= perMinute {
			if _, err := fmt.Fprintf(w, "%s: %s\n", f.label, line); err != nil {
				return err
			}
		}
	}
	return nil
}

var begun = time.Now()

// monotonic counts seconds, and never goes back.
func monotonic() float64 { return time.Since(begun).Seconds() }

// Main copies the logs to standard output until it fails.
func Main([]string) int {
	_, err := os.Stat(started)
	again := err == nil          // this program died, and has shown what is there
	f, err := os.Create(started) //nolint:gosec // a fixed file
	if err != nil {
		fmt.Fprintf(os.Stderr, "logs: %v\n", err)
		return 1
	}
	_ = f.Close()
	following := map[string]*Follower{}
	var order []string
	out := bufio.NewWriter(os.Stdout)
	for {
		paths, _ := filepath.Glob(htcep.Logs + "/*Log*")
		for _, path := range paths {
			base := filepath.Base(path)
			stem, _, _ := strings.Cut(base, ".")
			_, known := names[stem]
			if known && !strings.HasSuffix(base, ".old") && !strings.HasSuffix(base, ".testing") && following[path] == nil {
				following[path] = NewFollower(path, again)
				order = append(order, path)
			}
		}
		again = false
		for _, path := range order {
			if err := following[path].Show(out, monotonic); err != nil {
				return 1
			}
		}
		if err := out.Flush(); err != nil {
			return 1
		}
		time.Sleep(time.Second)
	}
}
