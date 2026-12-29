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
	"os"
	"path/filepath"
	"testing"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

func TestADockerThatDoesNotAnswerCannotTell(t *testing.T) {
	nat := htcep.Networks["nat"]
	for _, c := range []struct {
		name, script, want string
		known              bool
	}{
		{"ours", `echo "bridge chtc-jobs0"`, "", true},
		{"not ours", `[ "$2" = inspect ] && echo "bridge docker0"`, "network chtc-jobs is not ours", true},
		{"none", `[ "$2" = inspect ] && exit 1; exit 0`, "there is no network chtc-jobs", true},
		{"listed but not inspected", `[ "$2" = inspect ] && exit 1; echo 0123abcd`, "Docker does not answer", false},
		{"no daemon", `exit 1`, "Docker does not answer", false},
		{"slow", `exec sleep 10`, "Docker does not answer", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+c.script+"\n"), 0o700); err != nil { //nolint:gosec // a script for the test
				t.Fatal(err)
			}
			was := docker
			docker = filepath.Join(dir, "docker")
			defer func() { docker = was }()
			why, known := networkFault(context.Background(), nat)
			if why != c.want || known != c.known {
				t.Errorf("%q, %v; want %q, %v", why, known, c.want, c.known)
			}
		})
	}
}
