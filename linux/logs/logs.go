// Package logs copies HTCondor's logs to standard output, with the daemon's
// name on each line.
//
// The daemons write files and never wait for this. What a job was given or
// wrote is left out: the starter's log has whole commands, with the job's
// arguments and environment.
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
	"unicode"
	"unicode/utf8"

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
	stamp = regexp.MustCompile(`^\p{Nd}\p{Nd}/\p{Nd}\p{Nd}/\p{Nd}\p{Nd} \p{Nd}\p{Nd}:\p{Nd}\p{Nd}:\p{Nd}\p{Nd} `)
	noise = regexp.MustCompile(`STARTD_CRON job OWNER started|FILETRANSFER: (protocol|no test url|.* output:$)` +
		`|checking for job environment vars`)
	userinfo    = regexp.MustCompile(`://[^/` + htcep.SpaceClass + `'"]*@`)
	query       = regexp.MustCompile(`(://[^` + htcep.SpaceClass + `'"?]*)\?[^` + htcep.SpaceClass + `'"]*`)
	token       = regexp.MustCompile(`eyJ[\p{L}\p{N}_.-]{20,}`)
	unprintable = regexp.MustCompile(`[^\x20-\x7e]`)
)

// keywords introduce what a job was given. Each letter also stands for
// those that match it when case is ignored.
var keywords = []string{"arguments", "args", "environment", "env"}

// Clean is a line as it may be shown, or "" if none of it may.
func Clean(name, line string) string {
	line = decode(line)
	if name == "starter" && !stamp.MatchString(line) {
		return "" // the rest of something with a line break in it
	}
	if noise.MatchString(line) {
		return ""
	}
	line = cutDocker(line)
	line = cutKeywords(line)
	line = userinfo.ReplaceAllString(line, "://...@")
	line = query.ReplaceAllString(line, "${1}?...")
	line = token.ReplaceAllString(line, "(token)")
	line = unprintable.ReplaceAllString(line, "?")
	if len(line) > longest {
		line = line[:longest]
	}
	return strings.TrimRight(line, " ")
}

// cutDocker replaces the docker wrapper's command line, and what follows it.
func cutDocker(line string) string {
	wrapper := htcep.Lib + "/docker"
	var b strings.Builder
	for {
		i := strings.Index(line, wrapper)
		if i < 0 {
			break
		}
		end := i + len(wrapper)
		if next, _ := utf8.DecodeRuneInString(line[end:]); end < len(line) && word(next) {
			b.WriteString(line[:i+1])
			line = line[i+1:]
			continue
		}
		b.WriteString(line[:i] + "docker ...")
		line = line[restOfLine(line, end):]
	}
	b.WriteString(line)
	return b.String()
}

// cutKeywords replaces what follows a keyword.
func cutKeywords(line string) string {
	var b strings.Builder
	last := rune(-1)
	for i := 0; i < len(line); {
		if !word(last) {
			if end := keywordAt(line, i); end > 0 {
				b.WriteString(line[:end] + " ...")
				line = line[restOfLine(line, end):]
				i, last = 0, -1
				continue
			}
		}
		r, n := utf8.DecodeRuneInString(line[i:])
		i += n
		last = r
	}
	b.WriteString(line)
	return b.String()
}

// keywordAt is where a keyword that is a whole word at i ends, or 0.
func keywordAt(line string, i int) int {
	for _, k := range keywords {
		j := i
		for _, want := range k {
			r, n := utf8.DecodeRuneInString(line[j:])
			if n == 0 || !sameLetter(r, want) {
				j = -1
				break
			}
			j += n
		}
		if j < 0 {
			continue
		}
		if next, _ := utf8.DecodeRuneInString(line[j:]); j == len(line) || !word(next) {
			return j
		}
	}
	return 0
}

// sameLetter is whether r matches the lower-case ASCII letter want when case
// is ignored.
func sameLetter(r, want rune) bool {
	switch {
	case unicode.ToLower(r) == want:
		return true
	case want == 'i':
		return r == 'ı'
	case want == 's':
		return r == 'ſ'
	}
	return false
}

// restOfLine is where the line that goes on at i ends.
func restOfLine(line string, i int) int {
	if n := strings.IndexByte(line[i:], '\n'); n >= 0 {
		return i + n
	}
	return len(line)
}

// word is whether a character is part of a word: a letter, a number or _.
func word(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// decode is text read as UTF-8, with U+FFFD for each piece that is not.
func decode(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n <= 1 {
			b.WriteRune(utf8.RuneError)
			i += invalid(s[i:])
			continue
		}
		b.WriteString(s[i : i+n])
		i += n
	}
	return b.String()
}

// invalid is the length of the start of s that is one invalid piece: what
// begins a character and is cut short, or one byte.
func invalid(s string) int {
	lo, hi, size := byte(0x80), byte(0xbf), 0
	switch c := s[0]; {
	case 0xc2 <= c && c <= 0xdf:
		size = 2
	case c == 0xe0:
		lo, size = 0xa0, 3
	case c == 0xed:
		hi, size = 0x9f, 3
	case 0xe1 <= c && c <= 0xef:
		size = 3
	case c == 0xf0:
		lo, size = 0x90, 4
	case c == 0xf4:
		hi, size = 0x8f, 4
	case 0xf1 <= c && c <= 0xf3:
		size = 4
	default:
		return 1
	}
	n := 1
	for ; n < size && n < len(s); n++ {
		if s[n] < lo || s[n] > hi {
			break
		}
		lo, hi = 0x80, 0xbf
	}
	return n
}

// A Follower is one log file, followed through its rotation to another name.
type Follower struct {
	path   string
	file   *os.File
	rest   []byte
	name   string // the daemon's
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
			moved = inode(now) != inode(was)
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
func (f *Follower) Show(w io.Writer, clock func() float64) error {
	for _, raw := range f.Lines() {
		line := Clean(f.name, raw)
		if line == "" {
			continue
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
