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

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/release"
)

func TestWithoutUserns(t *testing.T) {
	in := "profile p {\n  userns,\n  userns create,\n  capability,\n  userns_thing x,\n}\n"
	if got, want := withoutUserns(in), "profile p {\n  capability,\n  userns_thing x,\n}\n"; got != want {
		t.Errorf("%q", got)
	}
}

// fakeDocker puts a docker on PATH that writes its arguments, a line each,
// to the file it returns, and says that every container runs.
func fakeDocker(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + log + `"
case "$1 $2" in
"info -f") echo systemd ;;
"inspect -f") echo true ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func TestStart(t *testing.T) {
	log := fakeDocker(t)
	c := release.Component{Name: "x", Image: "img", Command: []string{"sleep", "1"}, Network: "host", CapAdd: []string{"NET_ADMIN"},
		Env: map[string]string{"B": "2", "A": "1"}, GPUs: true, PidsLimit: 64, StopTimeoutSeconds: 5,
		Mounts:    []release.Mount{{Type: "bind", Source: "/run/x", Target: "/run/x", ReadOnly: true, Create: true}},
		ConfigDir: "/etc/x", Files: []release.File{{Path: "a.conf", Template: "A = 1\n"}}}
	start(&c, &options{noGPU: true})
	data, err := os.ReadFile(log) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	want := "run -d --name spark-x --cap-drop=ALL --security-opt=no-new-privileges --cgroup-parent=htc.slice --network=host " +
		"--cap-add=NET_ADMIN -e A=1 -e B=2 --pids-limit=64 --stop-timeout=5 --mount=type=bind,source=/run/x,target=/run/x,readonly " +
		"--mount=type=bind,source=/var/lib/spark-agent/x/config,target=/etc/x,readonly img sleep 1"
	if got := lines[len(lines)-1]; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
}

func TestATokenFileNeedsAToken(t *testing.T) {
	fakeDocker(t)
	defer func() {
		if r, ok := recover().(exit); !ok || r.msg != "agent: x needs --token" {
			t.Errorf("%v", r)
		}
	}()
	start(&release.Component{Name: "x", Image: "img", Network: "none", TokenFile: "/etc/t/pool"}, &options{})
}
