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

// attributeLine is a line of an ad in the history.
var attributeLine = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*) = (.*)\n$`)

// attributes are the attributes of an ad in the history, by their names in
// lower case, with their values as written, and whether the ad is as the
// startd writes one: every line an attribute, each name once, in the order
// that it writes them (shorter names first and then alphabetically, or, before
// HTCondor 24.2, alphabetically). The startd writes a string's line breaks as
// they are, so a value with a line break in it makes an ad that is not, whose
// lines cannot be told from attributes.
func attributes(ad []byte) (map[string]string, bool) {
	attrs := map[string]string{}
	fast, human := true, true
	var was string
	for line := range bytes.Lines(ad) {
		m := attributeLine.FindSubmatch(line)
		if m == nil {
			return attrs, false
		}
		name := string(m[1])
		lower := strings.ToLower(name)
		if _, ok := attrs[lower]; ok {
			return attrs, false
		}
		if was != "" {
			fast = fast && (len(was) < len(name) || len(was) == len(name) && strings.ToLower(was) < lower)
			human = human && was < name
		}
		was = name
		attrs[lower] = strings.TrimSpace(string(m[2]))
	}
	return attrs, fast || human
}

// ended is whether the job of an ad in the history was done or cut short, or
// "" if it never ran. The startd writes the ad as its starter exits:
// CompletionDate, RemoteWallClockTime, StarterExitStatus and the Badput
// attributes are its own. The starter adds JobPid and JobStartDate once the
// job runs and JobDuration once it has exited; as whoever submitted the job
// may have set these, they count only if the times are within the starter's.
func ended(attrs map[string]string) string {
	end, ok1 := number(attrs, "completiondate")
	took, ok2 := number(attrs, "remotewallclocktime")
	began, ok3 := number(attrs, "jobstartdate")
	if _, ok := attrs["jobpid"]; !ok || !ok1 || !ok2 || !ok3 || took > end || began+took+1 < end || began > end {
		return ""
	}
	if strings.EqualFold(attrs["badputcausedbypreemption"], "true") || strings.EqualFold(attrs["badputcausedbydraining"], "true") {
		return "cut"
	}
	if took, ok := number(attrs, "jobduration"); attrs["starterexitstatus"] != "0" || !ok || began+took > end+1 {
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

// bannerLine is the line that the startd writes after each ad: where the
// line before the ad starts, which is the banner of the ad before or 0, and
// the job's ID and CompletionDate. HTCondor 26.2 writes it without spaces
// around the equals signs, and may add DAGManJobId, JobBatchId and
// JobBatchName after CurrentTime.
var bannerLine = regexp.MustCompile(`^\*\*\* Offset ?= ?(-?[0-9]+) ClusterId ?= ?(-?[0-9]+) ProcId ?= ?(-?[0-9]+) Owner ?= ?".*?" ` +
	`CompletionDate ?= ?(-?[0-9]+)(?: CurrentTime ?= ?[0-9]+)?(?: [A-Za-z_][A-Za-z0-9_]*=.*)?\n$`)

// count is the jobs done and cut in the whole ads of a piece of history that
// starts at byte at of its file, how many bytes those ads take, where the
// banner of the last of them starts, and what the report says of each job
// that ran. last is where the banner of the ad before the piece starts, or 0.
//
// A line is the banner of an ad only if its Offset is where the banner before
// it starts: a line in a value that looks like a banner cannot know that.
// When a line that looked like one did not count, the next banner may give
// where that line starts: it is then a banner too, and its ad starts after
// the line its own Offset gives. An ad whose lines are not as the startd
// writes them, or whose banner does not give its ID and CompletionDate, is
// counted as cut, and only the banner's ID and time are said of it.
func count(b []byte, at, last int64) (done, cut, used, lastBanner int64, jobs []job) {
	// tally counts the ad with a banner.
	tally := func(ad []byte, m [][]byte) {
		attrs, ok := attributes(ad)
		how := ""
		if ok && attrs["clusterid"] == string(m[2]) && attrs["procid"] == string(m[3]) && attrs["completiondate"] == string(m[4]) {
			how = ended(attrs)
			if j, ok := jobOf(attrs, how); ok && how != "" {
				jobs = append(jobs, j)
			}
		} else {
			how = "cut"
			if j, ok := jobOf(map[string]string{"clusterid": string(m[2]), "procid": string(m[3]), "completiondate": string(m[4])}, how); ok {
				jobs = append(jobs, j)
			}
		}
		switch how {
		case "done":
			done++
		case "cut":
			cut++
		}
	}
	// skipped are the lines that looked like banners and did not count
	// since the last banner.
	type line struct {
		start, end, offset int64 // in b, but offset in the file
		m                  [][]byte
	}
	var skipped []line
	var pos int64
	lastBanner = last
	for text := range bytes.Lines(b) {
		start := pos
		pos += int64(len(text))
		m := bannerLine.FindSubmatch(text)
		if m == nil {
			continue
		}
		offset, err := strconv.ParseInt(string(m[1]), 10, 64)
		if err != nil {
			offset = -1
		}
		if err != nil || offset != lastBanner {
			i := slices.IndexFunc(skipped, func(l line) bool { return at+l.start == offset })
			if i < 0 {
				skipped = append(skipped, line{start, pos, offset, m})
				continue
			}
			s := skipped[i]
			from := used
			if o := s.offset - at; o >= used && o < s.start {
				from = o + int64(bytes.IndexByte(b[o:s.start], '\n')) + 1
			}
			tally(b[from:s.start], s.m)
			used = s.end
		}
		tally(b[used:start], m)
		used, lastBanner, skipped = pos, at+start, nil
	}
	return done, cut, used, lastBanner, jobs
}

// bannerOf is what tells a history file from another: a hash of its first
// ad's last line, which has the job's ID and the time, or "" if no ad is
// whole yet.
func bannerOf(start []byte) string {
	for line := range bytes.Lines(start) {
		if bannerLine.Match(line) {
			sum := sha256.Sum256(line)
			return hex.EncodeToString(sum[:])
		}
	}
	return ""
}

// fileCounts are what was read of a history file: how far, where the last
// banner read starts, the jobs done and cut in it, and its banner.
type fileCounts struct {
	Read   int64  `json:"read"`
	Last   int64  `json:"last"`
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
		if min(f.Read, f.Last, f.Done, f.Cut) < 0 || f.Last > f.Read {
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
		d, k, used, lastBanner, j := count(rest, seen.Read, seen.Last)
		found = append(found, j...)
		now := fileCounts{seen.Read + used, lastBanner, seen.Done + d, seen.Cut + k, ""}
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
