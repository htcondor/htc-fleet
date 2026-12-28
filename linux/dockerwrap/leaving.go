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

package dockerwrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/sif2oci"
)

// A job whose container cannot be created yet, because the disk is too full
// to convert its .sif image or the machine has a fault, waits for the startd
// to evict it; it then runs elsewhere. Failing instead would put it on hold:
// the starter holds a job whose "docker create" fails.
//
// The wait is recorded in a file of leavingDir named by the job's
// GlobalJobId, which the startd also publishes in the slot's ad, and the
// job holds a lock on the file while it waits. owner-probe publishes, in
// LeavingJobs, the jobs whose records are locked, and in SIFDiskFull whether
// a record of the disk from the last few minutes still finds too little
// free. The policy kills a leaving job's starter at once, without the time
// to vacate that a running job gets: the starter cannot stop a "docker
// create" that is still running, so only the end of its process family ends
// this program. It starts no .sif job while SIFDiskFull holds. The startd
// empties its EXECUTE directory, and so leavingDir, when it starts.
//
// The startd kills a leaving job's starter, and with it this program,
// within
//
//	10 s for owner-probe to publish the record: it runs every 5 s
//	     (STARTD_CRON_OWNER_PERIOD) and takes up to 5 s;
//	 5 s for the startd to evaluate PREEMPT (POLLING_INTERVAL). It retires
//	     the claim, which has no retirement time, and as WANT_VACATE is
//	     false goes to Preempting/Killing at once, which asks the starter
//	     for a fast shutdown;
//	30 s until it kills the starter's whole process family (KILLING_TIMEOUT).
//
// That is 45 s; leaveWait is more than twice that, for a machine that is
// slow to answer. A job that is not evicted by then fails, and is held.

const (
	// leaveWait is the least time that a job waits to be evicted.
	leaveWait = 2 * time.Minute
	// faultCheck is how often a job that waits over a fault asks again.
	faultCheck = time.Second
	// roomCheck is how often a job that waits for the disk looks for room
	// again.
	roomCheck = 5 * time.Second
	// recentFor is how long a record of the disk keeps .sif jobs off while
	// the disk still has less free than it needed: long enough for its job,
	// evicted, to match elsewhere rather than here again.
	recentFor = 5 * time.Minute
	// mostRecord is the most bytes of a record that are read.
	mostRecord = 64
)

// leavingDir is where jobs that wait to be evicted are recorded.
var leavingDir = filepath.Join(htcep.Execute, ".leaving")

// layerPerByte is how many times its compressed size a .sif image is taken
// to be, decompressed, before it is known: SquashFS with gzip or zstd keeps
// typical images in a half to a third of their size, and a PyTorch image of
// 3.2 GB held 5.9 GB.
const layerPerByte = 3

// tooFull is a conversion that the disk is too full for: it needs this many
// bytes free, or an unknown amount if 0.
type tooFull struct {
	need int64
	why  string
}

func (t tooFull) Error() string { return t.why }

// withImage is a tooFull with the size of the .sif image, which the job
// brings again: the free space it needs is that much more, and estimated
// from it if it is not known.
func (t tooFull) withImage(size int64) tooFull {
	if t.need <= 0 {
		t.need = sif2oci.Need(layerPerByte * size)
	}
	t.need += size
	t.why = fmt.Sprintf("the disk is too full to convert the .sif image: it needs %d MiB free, with the image", inMiB(t.need))
	return t
}

// inMiB is a size in whole MiB.
func inMiB(n int64) int64 { return (n + 1<<20 - 1) >> 20 }

var (
	// globalJobID is a GlobalJobId as the schedd makes it: its name, the
	// job's ID, and when it was submitted. It has no space or comma, which
	// would split it in a string list.
	globalJobID = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._@-]{0,199}#([0-9]{1,10})\.([0-9]{1,10})#[0-9]{1,20}$`)
	jobAdID     = regexp.MustCompile(`(?mi)^GlobalJobId[ \t]*=[ \t]*"([^"\\\n]*)"[ \t]*$`)
	jobID       = regexp.MustCompile(`^HTCJob([0-9]+)_([0-9]+)_`)
	neededSpace = regexp.MustCompile(`it needs ([0-9]+) MiB`)
)

// needed is the free space that sif-image said a conversion needs, or 0.
func needed(said string) int64 {
	m := neededSpace.FindStringSubmatch(said)
	if m == nil {
		return 0
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n > 1<<40 {
		return 0
	}
	return n << 20
}

// globalJobIDOf is the GlobalJobId of the job of a container, from the ad
// that the starter wrote in its directory, or "". It must name the job that
// the container's name does.
func (w wrapper) globalJobIDOf(ctx context.Context, j job) string {
	ad, ok := w.ad(ctx, j)
	if !ok {
		return ""
	}
	m := jobAdID.FindStringSubmatch(ad)
	if m == nil {
		return ""
	}
	id, named := globalJobID.FindStringSubmatch(m[1]), jobID.FindStringSubmatch(j.name)
	if id == nil || named == nil || id[1] != named[1] || id[2] != named[2] {
		return ""
	}
	return id[0]
}

// leaveFor records that a job waits to be evicted, for the disk, needing
// need bytes free, or over a fault of the machine if need is 0, until the
// function it returns is called. That keeps a record of the disk, if told
// to, for SIFDiskFull.
func (w wrapper) leaveFor(ctx context.Context, j job, need int64) func(keep bool) {
	mark := w.mark
	if mark == nil {
		mark = markLeaving
	}
	id := w.globalJobIDOf(ctx, j)
	if id == "" {
		htcep.Log("ContainerLog", "cannot record that job "+j.name+" waits to leave: its ad gives no GlobalJobId")
		return func(bool) {}
	}
	return mark(id, need)
}

// markLeaving writes the record of a job, by its GlobalJobId, and holds it
// locked until the function it returns is called. Records of more than
// recentFor that nobody holds are removed.
func markLeaving(id string, need int64) func(keep bool) {
	fail := func(err error) func(bool) {
		htcep.Log("ContainerLog", "cannot record that job "+id+" waits to leave: "+err.Error())
		return func(bool) {}
	}
	if err := os.MkdirAll(leavingDir, 0o755); err != nil { //nolint:gosec // read by owner-probe
		return fail(err)
	}
	removeOld(leavingDir, time.Now())
	path := filepath.Join(leavingDir, id)
	text := "fault\n"
	if need > 0 {
		text = "room " + strconv.FormatInt(need, 10) + "\n"
	}
	f, err := os.OpenFile(path+".new", os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, 0o644) //nolint:gosec // read by owner-probe
	if err != nil {
		return fail(err)
	}
	if _, err = f.WriteString(text); err == nil {
		if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil { //nolint:gosec // a file descriptor
			err = os.Rename(path+".new", path)
		}
	}
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path + ".new")
		return fail(err)
	}
	return func(keep bool) {
		if !keep || need <= 0 {
			_ = os.Remove(path)
		}
		_ = f.Close()
	}
}

// removeOld removes the records of more than recentFor that nobody holds.
func removeOld(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > recentFor && !held(path) {
			_ = os.Remove(path)
		}
	}
}

// held is whether a record is locked by the job that waits.
func held(path string) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) //nolint:gosec // a record in leavingDir
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB) //nolint:gosec // a file descriptor
	return errors.Is(err, unix.EWOULDBLOCK)
}

// Leaving is whether the disk, with free bytes free, is too full for a .sif
// image that a job could not convert in the last few minutes, and the
// GlobalJobIds of the jobs that wait to be evicted: over a fault, or for
// room that the disk still lacks.
func Leaving(free int64, now time.Time) (bool, []string) {
	return leavingIn(leavingDir, free, now)
}

func leavingIn(dir string, free int64, now time.Time) (bool, []string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, nil
	}
	full := false
	var jobs []string
	for _, e := range entries {
		if !globalJobID.MatchString(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(dir, e.Name())
		need, ok := readRecord(path)
		if !ok || need > 0 && need <= free {
			continue
		}
		full = full || need > 0 && now.Sub(info.ModTime()) <= recentFor
		if held(path) {
			jobs = append(jobs, e.Name())
		}
	}
	slices.Sort(jobs)
	return full, jobs
}

// readRecord is the free space that a record says a conversion needs, or 0
// for a fault.
func readRecord(path string) (int64, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) //nolint:gosec // a record in leavingDir
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, mostRecord))
	if err != nil {
		return 0, false
	}
	text := strings.TrimSpace(string(b))
	if text == "fault" {
		return 0, true
	}
	number, ok := strings.CutPrefix(text, "room ")
	n, err := strconv.ParseInt(number, 10, 64)
	return n, ok && err == nil && n > 0
}
