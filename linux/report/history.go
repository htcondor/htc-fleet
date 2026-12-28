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

package report

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// job is what the report says of a job that ended: the access point that
// sent it, its ID and project, when its starter started and ended, and
// whether it was done or cut.
type job struct {
	AP      string `json:"ap,omitempty"`
	ID      string `json:"id"`
	Project string `json:"project,omitempty"`
	Start   int64  `json:"start,omitempty"`
	End     int64  `json:"end"`
	Ended   string `json:"ended"`
}

// attributes are the attributes of an ad in the history, by their names in
// lower case, with their values as written.
func attributes(ad []byte) map[string]string {
	attrs := map[string]string{}
	for line := range bytes.Lines(ad) {
		if name, value, ok := bytes.Cut(bytes.TrimRight(line, "\r\n"), []byte(" = ")); ok {
			attrs[strings.ToLower(string(bytes.TrimSpace(name)))] = string(bytes.TrimSpace(value))
		}
	}
	return attrs
}

// ended is whether the job of an ad in the history was done or cut short, or
// "" if it never ran. The startd writes the ad as its starter exits:
// StarterExitStatus and the Badput attributes are its own, and the starter
// adds JobPid once the job runs and JobDuration once it has exited.
func ended(attrs map[string]string) string {
	if _, ok := attrs["jobpid"]; !ok {
		return ""
	}
	if strings.EqualFold(attrs["badputcausedbypreemption"], "true") || strings.EqualFold(attrs["badputcausedbydraining"], "true") {
		return "cut"
	}
	status, ok := attrs["starterexitstatus"]
	if !ok {
		status = "0"
	}
	if _, ok := attrs["jobduration"]; status != "0" || !ok {
		return "cut"
	}
	return "done"
}

var escaped = regexp.MustCompile(`\\(.)`)

// str is a string of an ad that people may read, or "": printable, and at
// most most bytes.
func str(value string, most int) string {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' || !utf8.ValidString(value) {
		return ""
	}
	s := escaped.ReplaceAllString(value[1:len(value)-1], "$1")
	if len(s) == 0 || len(s) > most || strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return ""
	}
	return s
}

// number is a whole number of zero or more of an attribute, and whether it
// is one.
func number(attrs map[string]string, name string) (int64, bool) {
	n, err := strconv.ParseFloat(attrs[name], 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n >= most {
		return 0, false
	}
	return int64(n), true
}

// jobOf is what the report says of a job that ended, or false. The startd
// sets CompletionDate and RemoteWallClockTime as the starter exits. Who ran
// the job, and what, are left out.
func jobOf(attrs map[string]string, how string) (job, bool) {
	cluster, ok1 := number(attrs, "clusterid")
	proc, ok2 := number(attrs, "procid")
	end, ok3 := number(attrs, "completiondate")
	if !ok1 || !ok2 || !ok3 || end == 0 {
		return job{}, false
	}
	j := job{ID: strconv.FormatInt(cluster, 10) + "." + strconv.FormatInt(proc, 10), End: end, Ended: how,
		Project: str(attrs["projectname"], text)}
	if parts := strings.Split(str(attrs["globaljobid"], 1024), "#"); len(parts) == 3 && len(parts[0]) <= text {
		j.AP = parts[0]
	}
	if took, ok := number(attrs, "remotewallclocktime"); ok && took <= end {
		j.Start = end - took
	}
	return j, true
}

// isBanner is whether a line is the last of an ad.
func isBanner(line []byte) bool {
	return bytes.HasPrefix(line, []byte("*** ")) && bytes.HasSuffix(line, []byte("\n"))
}

// count is the jobs done and cut in the whole ads of a piece of history, how
// many bytes those ads take, and what the report says of each job that ran.
// Each ad ends with a line that starts with ***.
func count(b []byte) (done, cut, used int64, jobs []job) {
	var at int64
	for line := range bytes.Lines(b) {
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
			if j, ok := jobOf(attrs, how); ok {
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
	for line := range bytes.Lines(start) {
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
	Read   int64  `json:"read"`
	Done   int64  `json:"done"`
	Cut    int64  `json:"cut"`
	Banner string `json:"banner"`
}

// counted is what history-counted.json holds: the counts by inode, which
// keeps those of files that went away, and the jobs done and cut in files
// whose inodes another file has.
type counted struct {
	Files map[string]fileCounts `json:"files"`
	Gone  []int64               `json:"gone"`
}

// readCounted is what history-counted.json holds, or nothing if it holds
// nothing that this program writes.
func readCounted(path string) counted {
	var c counted
	if readJSON(path, &c) != nil || c.Files == nil || len(c.Gone) != 2 || min(c.Gone[0], c.Gone[1]) < 0 {
		return counted{Files: map[string]fileCounts{}, Gone: []int64{0, 0}}
	}
	for _, f := range c.Files {
		if min(f.Read, f.Done, f.Cut) < 0 {
			return counted{Files: map[string]fileCounts{}, Gone: []int64{0, 0}}
		}
	}
	return c
}

// history is the jobs done and cut since the container started, from the
// startd's history, and the last that ended. The startd rotates it by
// renaming the file, so each file is known by its inode and the start of its
// first ad, and what was read of it is not read again. Files that went away
// still count.
func history(path, countedPath, kept string) (done, cut int64, jobs []job) {
	c := readCounted(countedPath)
	var found []job
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), filepath.Base(path)) {
			continue
		}
		inode, banner, seen, rest, ok := readHistory(filepath.Join(filepath.Dir(path), e.Name()), &c)
		if !ok {
			continue
		}
		d, k, used, j := count(rest)
		found = append(found, j...)
		now := fileCounts{seen.Read + used, seen.Done + d, seen.Cut + k, ""}
		if now.Read != 0 {
			now.Banner = banner
		}
		c.Files[inode] = now
	}
	writeJSON(countedPath, c)
	done, cut = c.Gone[0], c.Gone[1]
	for _, f := range c.Files {
		done += f.Done
		cut += f.Cut
	}
	return done, cut, last(found, kept)
}

// readHistory reads what is new of a history file: its inode, its banner,
// what was read of it before, and the rest. A file that another had the
// inode of is read anew, and what was counted of the other goes to gone.
func readHistory(name string, c *counted) (inode, banner string, seen fileCounts, rest []byte, ok bool) {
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
	banner = bannerOf(start[:n])
	seen = c.Files[inode]
	if seen.Read > fi.Size() || seen.Banner != "" && seen.Banner != banner { // another file has the inode
		c.Gone[0] += seen.Done
		c.Gone[1] += seen.Cut
		seen = fileCounts{}
	}
	if _, err := f.Seek(seen.Read, io.SeekStart); err != nil {
		return "", "", fileCounts{}, nil, false
	}
	if rest, err = io.ReadAll(f); err != nil {
		return "", "", fileCounts{}, nil, false
	}
	return inode, banner, seen, rest, true
}

// last is the jobs that ended last, newest first, of those kept at path
// and those new. A job that is listed already is listed once.
func last(found []job, path string) []job {
	var was []job
	if readJSON(path, &was) != nil || slices.ContainsFunc(was, func(j job) bool { return j.ID == "" || j.End == 0 }) {
		was = nil
	}
	var jobs []job
	at := map[string]int{}
	for _, j := range slices.Concat(was, found) {
		key := j.AP + "\x00" + j.ID + "\x00" + strconv.FormatInt(j.End, 10)
		if i, ok := at[key]; ok {
			jobs[i] = j
		} else {
			at[key] = len(jobs)
			jobs = append(jobs, j)
		}
	}
	slices.SortStableFunc(jobs, func(a, b job) int { return cmp.Compare(b.End, a.End) })
	jobs = jobs[:min(len(jobs), list)]
	if !slices.Equal(jobs, was) {
		writeJSON(path, jobs)
	}
	return jobs
}
