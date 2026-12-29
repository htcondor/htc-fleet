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
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

var jobName = regexp.MustCompile(`^HTCJob([0-9]+)_([0-9]+)_([A-Za-z0-9_]*)_PID[0-9]+$`)

// jobOf is the job in a container's name, such as HTCJob12_0_slot1_1_PID345.
func jobOf(container string) string {
	m := jobName.FindStringSubmatch(container)
	if m == nil {
		return container
	}
	return strings.TrimSpace(fmt.Sprintf("job %s.%s %s", m[1], m[2], m[3]))
}

// state is Docker's account of a container's state.
type state struct {
	Running, OOMKilled    bool
	StartedAt, FinishedAt string
	ExitCode              int
	Error                 string
}

// result is how a container ended, or false if Docker's times cannot be
// read.
func result(s state) (string, bool) {
	switch {
	case s.Running:
		return "killed", true
	case strings.HasPrefix(s.StartedAt, "0001"):
		why := s.Error
		if why == "" {
			why = "no reason given"
		}
		return "did not start: " + truncate(why, 300), true
	}
	start, err1 := time.Parse(time.RFC3339Nano, s.StartedAt)
	end, err2 := time.Parse(time.RFC3339Nano, s.FinishedAt)
	if err1 != nil || err2 != nil {
		return "", false
	}
	took := int64(end.Truncate(time.Second).Sub(start.Truncate(time.Second)) / time.Second)
	out := fmt.Sprintf("exit code %d after %d s", s.ExitCode, took)
	if s.OOMKilled {
		out += ", out of memory"
	}
	return out, true
}

// truncate is at most the first n characters of a text.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// logResults logs how each container ended, before it is removed.
func logResults(ctx context.Context, containers []string) {
	for _, c := range containers {
		out, err := output(ctx, 10*time.Second, docker, "container", "inspect", "-f",
			"[{{json .State}}, {{json .Config.Image}}]", c)
		if err != nil {
			continue // it is gone already
		}
		if line, ok := describe(c, out); ok {
			htcep.Log("ContainerLog", line)
		}
	}
}

// describe is the log's line for a container, from Docker's account of its
// state and image.
func describe(container, inspected string) (string, bool) {
	var pair [2]json.RawMessage
	var s state
	var image string
	if json.Unmarshal([]byte(inspected), &pair) != nil || json.Unmarshal(pair[0], &s) != nil || json.Unmarshal(pair[1], &image) != nil {
		return "", false
	}
	r, ok := result(s)
	return fmt.Sprintf("%s: %s; image %s", jobOf(container), r, image), ok
}

// leftBehind are jobs' containers that their starters did not remove.
func leftBehind(ctx context.Context) []string {
	out, err := output(ctx, 10*time.Second, docker, "ps", "-a", "--filter=label="+label, "--filter=status=exited",
		"--format={{.Names}}")
	if err != nil {
		return nil
	}
	return strings.Fields(out)
}
