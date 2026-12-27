package report

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// splitLines are the lines of bytes, each with its end: \n, \r\n or \r.
func splitLines(b []byte) [][]byte {
	var out [][]byte
	for len(b) > 0 {
		i := bytes.IndexAny(b, "\r\n")
		if i < 0 {
			out = append(out, b)
			break
		}
		end := i + 1
		if b[i] == '\r' && end < len(b) && b[end] == '\n' {
			end++
		}
		out = append(out, b[:end])
		b = b[end:]
	}
	return out
}

// trimLine is a line without its end.
func trimLine(line []byte) []byte { return bytes.TrimRight(line, "\r\n") }

// asciiSpace is the white space that bytes are stripped of.
const asciiSpace = " \t\n\r\v\f"

// attributes are the attributes of an ad in the history, by their names in
// lower case, with their values as written.
func attributes(ad []byte) map[string][]byte {
	attrs := map[string][]byte{}
	for _, line := range splitLines(ad) {
		name, value, ok := bytes.Cut(trimLine(line), []byte(" = "))
		if ok {
			attrs[string(bytes.ToLower(bytes.Trim(name, asciiSpace)))] = bytes.Trim(value, asciiSpace)
		}
	}
	return attrs
}

// ended is whether the job of an ad in the history was done or cut short, or
// "" if it never ran. The startd writes the ad as its starter exits:
// StarterExitStatus and the Badput attributes are its own, and the starter
// adds JobPid once the job runs and JobDuration once it has exited.
func ended(attrs map[string][]byte) string {
	if _, ok := attrs["jobpid"]; !ok {
		return ""
	}
	if string(bytes.ToLower(attrs["badputcausedbypreemption"])) == "true" || string(bytes.ToLower(attrs["badputcausedbydraining"])) == "true" {
		return "cut"
	}
	status, ok := attrs["starterexitstatus"]
	if !ok {
		status = []byte("0")
	}
	if _, ok := attrs["jobduration"]; string(status) != "0" || !ok {
		return "cut"
	}
	return "done"
}

var escaped = regexp.MustCompile(`\\(.)`)

// str is a string of an ad that people may read, or "": printable, and at
// most most bytes.
func str(value []byte, most int) string {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' || !utf8.Valid(value[1:len(value)-1]) {
		return ""
	}
	s := escaped.ReplaceAllString(string(value[1:len(value)-1]), "$1")
	if len(s) == 0 || len(s) > most {
		return ""
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return ""
		}
	}
	return s
}

// number is a whole number of zero or more from an ad, and whether it is
// one.
func number(value []byte, ok bool) (int64, bool) {
	if !ok || bytes.ContainsFunc(value, func(r rune) bool { return r >= utf8.RuneSelf }) {
		return 0, false
	}
	n, ok := htcep.ParseFloat(string(value))
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n >= most {
		return 0, false
	}
	return int64(n), true
}

// numberOf is number of an attribute.
func numberOf(attrs map[string][]byte, name string) (int64, bool) {
	v, ok := attrs[name]
	return number(v, ok)
}

// job is what the report says of a job that ended, or false: the access
// point that sent it, its ID and project, and when its starter started and
// ended. The startd sets CompletionDate and RemoteWallClockTime as the
// starter exits. Who ran the job, and what, are left out.
func job(attrs map[string][]byte, how string) (jvalue, bool) {
	cluster, ok1 := numberOf(attrs, "clusterid")
	proc, ok2 := numberOf(attrs, "procid")
	end, ok3 := numberOf(attrs, "completiondate")
	if !ok1 || !ok2 || !ok3 || end == 0 {
		return jvalue{}, false
	}
	out := jObject()
	if parts := strings.Split(str(attrs["globaljobid"], 1024), "#"); len(parts) == 3 && parts[0] != "" && len(parts[0]) <= text {
		out.set("ap", jString(parts[0]))
	}
	out.set("id", jString(strconv.FormatInt(cluster, 10)+"."+strconv.FormatInt(proc, 10)))
	if project := str(attrs["projectname"], text); project != "" {
		out.set("project", jString(project))
	}
	if took, ok := numberOf(attrs, "remotewallclocktime"); ok && took <= end {
		out.set("start", jInt(end-took))
	}
	out.set("end", jInt(end))
	out.set("ended", jString(how))
	return out, true
}

// banner says what each ad's last line starts with.
var banner = []byte("*** ")

// isBanner is whether a line is the last of an ad.
func isBanner(line []byte) bool {
	return bytes.HasPrefix(line, banner) && bytes.HasSuffix(line, []byte("\n"))
}

// count is the jobs done and cut in the whole ads of a piece of history, how
// many bytes those ads take, and what the report says of each job that ran.
// Each ad ends with a line that starts with ***.
func count(b []byte) (done, cut, used int64, jobs []jvalue) {
	var at int64
	for _, line := range splitLines(b) {
		at += int64(len(line))
		if !isBanner(line) {
			continue
		}
		attrs := attributes(b[used : at-int64(len(line))])
		how := ended(attrs)
		switch how {
		case "done":
			done++
		case "cut":
			cut++
		}
		if how != "" {
			if j, ok := job(attrs, how); ok {
				jobs = append(jobs, j)
			}
		}
		used = at
	}
	return done, cut, used, jobs
}

// bannerOf is what tells a history file from another: a hash of its first
// ad's last line, which has the job's ID and the time, or "" if no ad is
// whole yet.
func bannerOf(start []byte) string {
	for _, line := range splitLines(start) {
		if isBanner(line) {
			sum := sha256.Sum256(line)
			return hex.EncodeToString(sum[:])
		}
	}
	return ""
}

// fileCounts are what was read of a history file: how far, the jobs done and
// cut in it, and its banner.
type fileCounts struct {
	read, done, cut int64
	banner          string
}

func (c fileCounts) json() jvalue {
	out := jObject()
	out.set("read", jInt(c.read))
	out.set("done", jInt(c.done))
	out.set("cut", jInt(c.cut))
	out.set("banner", jString(c.banner))
	return out
}

// intOf is a value as a whole number, as int() reads it, and whether it
// reads.
func intOf(v jvalue) (*big.Int, bool) {
	switch v.kind {
	case jint:
		return v.i, true
	case jbool:
		if v.b {
			return big.NewInt(1), true
		}
		return new(big.Int), true
	case jfloat:
		if math.IsNaN(v.f) || math.IsInf(v.f, 0) {
			return nil, false
		}
		n, _ := big.NewFloat(math.Trunc(v.f)).Int(nil)
		return n, true
	case jstring:
		n, ok := htcep.ParseInt(v.s)
		return big.NewInt(n), ok
	}
	return nil, false
}

// items are what iterating over a value gives: an array's items, an
// object's keys or a string's characters.
func items(v jvalue) ([]jvalue, bool) {
	switch v.kind {
	case jarray:
		return v.arr, true
	case jobject:
		var out []jvalue
		for _, k := range v.keys {
			out = append(out, jString(k))
		}
		return out, true
	case jstring:
		var out []jvalue
		for _, r := range v.s {
			out = append(out, jString(string(r)))
		}
		return out, true
	}
	return nil, false
}

// readCounted is what history-counted.json holds: the counts by inode, in
// an object that keeps what it holds of files that went away, and the jobs
// done and cut in files whose inodes another file has; or nothing if it
// holds nothing that this program writes.
func readCounted(path string) (files jvalue, gone [2]*big.Int) {
	files, gone = jObject(), [2]*big.Int{new(big.Int), new(big.Int)}
	t, ok := readText(path)
	if !ok {
		return files, gone
	}
	known, err := parseJSON(t, false)
	if err != nil {
		return files, gone
	}
	f, ok1 := known.get("files")
	g, ok2 := known.get("gone")
	if !ok1 || !ok2 || !f.isObject() {
		return files, gone
	}
	list, ok := items(g)
	if !ok || len(list) != 2 {
		return files, gone
	}
	var n [2]*big.Int
	for i, v := range list {
		if n[i], ok = intOf(v); !ok || n[i].Sign() < 0 {
			return files, gone
		}
	}
	for _, k := range f.keys {
		v := f.vals[k]
		for i, name := range []string{"read", "done", "cut", "banner"} {
			x, ok := v.get(name)
			if !ok || i < 3 && (x.kind != jint || x.i.Sign() < 0 || !x.i.IsInt64()) || i == 3 && x.kind != jstring {
				return files, gone
			}
		}
	}
	return f, n
}

// countsOf are the counts of a file that history-counted.json holds.
func countsOf(v jvalue) fileCounts {
	n := func(k string) int64 { x, _ := v.get(k); return x.i.Int64() }
	b, _ := v.get("banner")
	return fileCounts{n("read"), n("done"), n("cut"), b.s}
}

var globMeta = strings.NewReplacer(`*`, `\*`, `?`, `\?`, `[`, `\[`, `\`, `\\`)

// history is the jobs done and cut since the container started, from the
// startd's history, and the last that ended. The startd rotates it by
// renaming the file, so each file is known by its inode and the start of its
// first ad, and what was read of it is not read again. Files that went away
// still count.
func history(path, counted, kept string) (done, cut *big.Int, jobs []jvalue) {
	files, gone := readCounted(counted)
	var found []jvalue
	names, _ := filepath.Glob(globMeta.Replace(path) + "*")
	for _, name := range names {
		inode, firstBanner, seen, rest, ok := readHistory(name, files, &gone)
		if !ok {
			continue
		}
		d, c, used, j := count(rest)
		found = append(found, j...)
		now := fileCounts{seen.read + used, seen.done + d, seen.cut + c, ""}
		if now.read != 0 {
			now.banner = firstBanner
		}
		files.set(inode, now.json())
	}
	state := jObject()
	state.set("files", files)
	g := jvalue{kind: jarray, arr: []jvalue{{kind: jint, i: gone[0]}, {kind: jint, i: gone[1]}}}
	state.set("gone", g)
	replace(counted, state.text(false))
	done, cut = new(big.Int).Set(gone[0]), new(big.Int).Set(gone[1])
	for _, k := range files.keys {
		c := countsOf(files.vals[k])
		done.Add(done, big.NewInt(c.done))
		cut.Add(cut, big.NewInt(c.cut))
	}
	return done, cut, last(found, kept)
}

// readHistory reads what is new of a history file: its inode, its banner,
// what was read of it before, and the rest. A file that another had the
// inode of is read anew, and what was counted of the other goes to gone.
func readHistory(name string, files jvalue, gone *[2]*big.Int) (inode, firstBanner string, seen fileCounts, rest []byte, ok bool) {
	f, err := os.Open(name) //nolint:gosec // the startd's history
	if err != nil {
		return "", "", fileCounts{}, nil, false
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		return "", "", fileCounts{}, nil, false
	}
	ino, ok := inodeOf(fi)
	if !ok {
		return "", "", fileCounts{}, nil, false
	}
	inode = strconv.FormatUint(ino, 10)
	start := make([]byte, first)
	n, err := io.ReadFull(f, start)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", "", fileCounts{}, nil, false
	}
	firstBanner = bannerOf(start[:n])
	if v, ok := files.vals[inode]; ok && len(v.keys) > 0 {
		seen = countsOf(v)
	}
	if seen.read > fi.Size() || seen.banner != "" && seen.banner != firstBanner { // another file has the inode
		gone[0] = new(big.Int).Add(gone[0], big.NewInt(seen.done))
		gone[1] = new(big.Int).Add(gone[1], big.NewInt(seen.cut))
		seen = fileCounts{}
	}
	if _, err := f.Seek(seen.read, io.SeekStart); err != nil {
		return "", "", fileCounts{}, nil, false
	}
	rest, err = io.ReadAll(f)
	if err != nil {
		return "", "", fileCounts{}, nil, false
	}
	return inode, firstBanner, seen, rest, true
}

// last is the list jobs that ended last, newest first, of those kept at path
// and those new. A job that is listed already is listed once.
func last(found []jvalue, path string) []jvalue {
	was := readEnded(path)
	type keyed struct {
		key string
		job jvalue
	}
	var jobs []keyed
	at := map[string]int{}
	for _, j := range append(append([]jvalue{}, was...), found...) {
		ap, _ := j.get("ap")
		id, _ := j.get("id")
		end, _ := j.get("end")
		key := ap.text(true) + "\x00" + id.s + "\x00" + end.i.String()
		if i, ok := at[key]; ok {
			jobs[i].job = j
		} else {
			at[key] = len(jobs)
			jobs = append(jobs, keyed{key, j})
		}
	}
	slices.SortStableFunc(jobs, func(a, b keyed) int {
		x, _ := a.job.get("end")
		y, _ := b.job.get("end")
		return y.i.Cmp(x.i)
	})
	var out []jvalue
	for _, k := range jobs[:min(len(jobs), list)] {
		out = append(out, k.job)
	}
	encoded := func(js []jvalue) string { return jvalue{kind: jarray, arr: js}.text(false) }
	if encoded(out) != encoded(was) {
		replace(path, encoded(out))
	}
	return out
}

// readEnded is the jobs kept at path, or none if it holds nothing that this
// program writes.
func readEnded(path string) []jvalue {
	t, ok := readText(path)
	if !ok {
		return nil
	}
	was, err := parseJSON(t, false)
	if err != nil || was.kind != jarray {
		return nil
	}
	for _, j := range was.arr {
		id, ok1 := j.get("id")
		end, ok2 := j.get("end")
		if !j.isObject() || !ok1 || id.kind != jstring || !ok2 || end.kind != jint {
			return nil
		}
	}
	return was.arr
}
