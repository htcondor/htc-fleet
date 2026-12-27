package cache

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

const (
	perMinute = 60  // lines of Pelican's that go to the log
	longest   = 600 // characters of a line that go to the log
)

// forward copies Pelican's messages to the log, without what "logs" leaves
// out, and not too many.
func forward(r io.Reader, out io.Writer) {
	started := time.Now()
	in := bufio.NewReader(r)
	minute, count := int64(0), 0
	for {
		raw, err := in.ReadBytes('\n')
		if len(raw) > 0 {
			now := int64(time.Since(started) / time.Minute)
			if now == minute {
				count++
			} else {
				count = 1
			}
			minute = now
			line, ok := clean(strings.TrimRight(decode(raw), "\n"))
			if ok && line != "" && count <= perMinute {
				fmt.Fprintf(out, "pelican: %s\n", line)
			}
		}
		if err != nil {
			return
		}
	}
}

const space = `\t\n\v\f\r\x1c-\x1f \x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

var (
	noise    = regexp.MustCompile(`STARTD_CRON job OWNER started|FILETRANSFER: (?:protocol|no test url|.* output:$)|checking for job environment vars`)
	docker   = htcep.Lib + "/docker"
	argWords = []*regexp.Regexp{
		regexp.MustCompile(`^` + anyCase("arguments")),
		regexp.MustCompile(`^` + anyCase("args")),
		regexp.MustCompile(`^` + anyCase("environment")),
		regexp.MustCompile(`^` + anyCase("env")),
	}
	userinfo = regexp.MustCompile(`://[^/` + space + `'"]*@`)
	query    = regexp.MustCompile(`(://[^` + space + `'"?]*)\?[^` + space + `'"]*`)
	token    = regexp.MustCompile(`eyJ[\p{L}\p{N}_.-]{20,}`)
)

// clean is a line of a log as it may be shown, and false if it may not.
func clean(line string) (string, bool) {
	if noise.MatchString(line) {
		return "", false
	}
	line = cutDocker(line)
	line = cutArguments(line)
	line = userinfo.ReplaceAllString(line, "://...@")
	line = query.ReplaceAllString(line, "${1}?...")
	line = token.ReplaceAllString(line, "(token)")
	b := make([]byte, 0, len(line))
	for _, r := range line {
		if r < 0x20 || r > 0x7e {
			r = '?'
		}
		b = append(b, byte(r))
		if len(b) == longest {
			break
		}
	}
	return strings.TrimRight(string(b), " "), true
}

// isWord is whether a character is a letter, a digit or an underscore.
func isWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// wordEnds is whether a word ends at i.
func wordEnds(s string, i int) bool {
	for _, r := range s[i:] {
		return !isWord(r)
	}
	return true
}

// cutDocker cuts the docker wrapper's command line from a line.
func cutDocker(line string) string {
	for at := 0; ; {
		i := strings.Index(line[at:], docker)
		if i < 0 {
			return line
		}
		i += at
		if wordEnds(line, i+len(docker)) {
			return line[:i] + "docker ..."
		}
		at = i + 1
	}
}

// cutArguments cuts a line after the first word that may be followed by a
// job's arguments or environment.
func cutArguments(line string) string {
	prev := rune(-1)
	for i, r := range line {
		if prev < 0 || !isWord(prev) {
			for _, w := range argWords {
				if m := w.FindStringIndex(line[i:]); m != nil && wordEnds(line, i+m[1]) {
					return line[:i+m[1]] + " ..."
				}
			}
		}
		prev = r
	}
	return line
}
