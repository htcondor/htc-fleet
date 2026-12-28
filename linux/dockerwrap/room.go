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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/sif2oci"
)

// A conversion that the disk is too full for is recorded, by the job's
// JobId and with the free space it needed, in a file of roomDir. owner-probe
// reads them: the startd evicts a job whose conversion found no room in the
// last few minutes, and starts no .sif job while the disk has less free than
// one conversion of the last hour needed. The job then runs elsewhere. The
// startd empties its EXECUTE directory, and so roomDir, when it starts.

// roomDir is where conversions that the disk was too full for are recorded.
var roomDir = filepath.Join(htcep.Execute, ".sif-room")

const (
	// fullFor is how long a conversion's record keeps .sif jobs off.
	fullFor = time.Hour
	// leaveWithin is how long after a conversion's record its job is
	// evicted.
	leaveWithin = 5 * time.Minute
	// mostRecord is the most bytes of a record that are read.
	mostRecord = 32
)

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
	jobID       = regexp.MustCompile(`^HTCJob([0-9]+)_([0-9]+)_`)
	recordName  = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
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

// recordFull records that the conversion of a job's image, in the container
// of this name, needs this many bytes free. Records older than fullFor are
// removed.
func recordFull(container string, need int64) {
	m := jobID.FindStringSubmatch(container)
	if m == nil {
		return
	}
	if err := os.MkdirAll(roomDir, 0o755); err != nil { //nolint:gosec // read by owner-probe
		htcep.Log("ContainerLog", "cannot record that the disk is too full: "+err.Error())
		return
	}
	now := time.Now()
	if entries, err := os.ReadDir(roomDir); err == nil {
		for _, e := range entries {
			if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > fullFor {
				_ = os.Remove(filepath.Join(roomDir, e.Name()))
			}
		}
	}
	path := filepath.Join(roomDir, m[1]+"."+m[2])
	if err := os.WriteFile(path+".new", []byte(strconv.FormatInt(need, 10)+"\n"), 0o644); err != nil { //nolint:gosec // read by owner-probe
		htcep.Log("ContainerLog", "cannot record that the disk is too full: "+err.Error())
		return
	}
	if err := os.Rename(path+".new", path); err != nil {
		htcep.Log("ContainerLog", "cannot record that the disk is too full: "+err.Error())
	}
}

// NoRoom is whether the disk, with free bytes free, is too full for a .sif
// image that a job could not convert in the last hour, and the JobIds of
// the jobs, in the last few minutes, whose conversions still lack room.
func NoRoom(free int64, now time.Time) (bool, []string) {
	return noRoomIn(roomDir, free, now)
}

func noRoomIn(dir string, free int64, now time.Time) (bool, []string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, nil
	}
	full := false
	var jobs []string
	for _, e := range entries {
		if !recordName.MatchString(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		age := now.Sub(info.ModTime())
		need, ok := readRecord(filepath.Join(dir, e.Name()))
		if !ok || age > fullFor || need <= free {
			continue
		}
		full = true
		if age <= leaveWithin {
			jobs = append(jobs, e.Name())
		}
	}
	slices.Sort(jobs)
	return full, jobs
}

// readRecord is the free space that a record says a conversion needs.
func readRecord(path string) (int64, bool) {
	f, err := os.Open(path) //nolint:gosec // a record in roomDir
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, mostRecord))
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n, err == nil && n > 0
}
