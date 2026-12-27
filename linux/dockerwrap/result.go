package dockerwrap

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

var jobName = htcep.Whole(`HTCJob([0-9]+)_([0-9]+)_([A-Za-z0-9_]*)_PID[0-9]+`)

// jobOf is the job in a container's name, such as HTCJob12_0_slot1_1_PID345.
func jobOf(container string) string {
	m := jobName.FindStringSubmatch(container)
	if m == nil {
		return container
	}
	return htcep.TrimSpace(fmt.Sprintf("job %s.%s %s", m[1], m[2], m[3]))
}

// state is Docker's account of a container's state.
type state map[string]any

// result is how a container ended, or false if Docker's account of its
// state lacks something.
func result(s state) (string, bool) {
	running, ok1 := s["Running"]
	started, ok2 := s["StartedAt"].(string)
	if !ok1 || !ok2 {
		return "", false
	}
	if truthy(running) {
		return "killed", true
	}
	if strings.HasPrefix(started, "0001") {
		why, ok := s["Error"]
		if !ok {
			return "", false
		}
		text := "no reason given"
		if truthy(why) {
			text = shown(why)
		}
		return "did not start: " + htcep.Prefix(text, 300), true
	}
	code, ok1 := s["ExitCode"]
	finished, ok2 := s["FinishedAt"].(string)
	oom, ok3 := s["OOMKilled"]
	if !ok1 || !ok2 || !ok3 {
		return "", false
	}
	took, ok := seconds(started, finished)
	if !ok {
		return "", false
	}
	out := fmt.Sprintf("exit code %s after %d s", shown(code), took)
	if truthy(oom) {
		out += ", out of memory"
	}
	return out, true
}

// seconds are the whole seconds between two of Docker's times.
func seconds(start, end string) (int64, bool) {
	var t [2]time.Time
	for i, s := range []string{start, end} {
		var err error
		if t[i], err = time.Parse("2006-01-02T15:04:05", htcep.Prefix(s, 19)); err != nil {
			return 0, false
		}
	}
	return int64(t[1].Sub(t[0]) / time.Second), true
}

// truthy is whether a JSON value is neither false, null, zero nor empty.
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

// shown is a JSON value as a log line shows it.
func shown(v any) string {
	switch v := v.(type) {
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case string:
		return v
	case json.Number:
		if n, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			return strconv.FormatInt(n, 10)
		}
		return string(v)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// logResults logs how each container ended, before it is removed.
func logResults(ctx context.Context, containers []string) {
	for _, c := range containers {
		out, err := output(ctx, 10*time.Second, docker, "container", "inspect", "-f",
			"[{{json .State}}, {{json .Config.Image}}]", c)
		if err != nil {
			continue // it is gone already
		}
		var pair []any
		d := json.NewDecoder(bytes.NewReader([]byte(out)))
		d.UseNumber()
		if d.Decode(&pair) != nil || d.More() || len(pair) != 2 {
			continue
		}
		s, ok := pair[0].(map[string]any)
		if !ok {
			continue
		}
		if r, ok := result(s); ok {
			htcep.Log("ContainerLog", fmt.Sprintf("%s: %s; image %s", jobOf(c), r, shown(pair[1])))
		}
	}
}

// leftBehind are jobs' containers that their starters did not remove.
func leftBehind(ctx context.Context) []string {
	out, err := output(ctx, 10*time.Second, docker, "ps", "-a", "--filter=label="+label, "--filter=status=exited",
		"--format={{.Names}}")
	if err != nil {
		return nil
	}
	return htcep.Fields(out)
}
