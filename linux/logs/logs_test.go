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

package logs

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

const stamped = "12/16/26 17:53:31 "

func TestNothingOfAJob(t *testing.T) {
	for _, line := range []string{
		"Attempting to run: " + htcep.Lib + "/docker create --name X -e A=SECRET alpine ./run SECRET",
		"'" + htcep.Lib + "/docker start -a X' did not exit successfully (code 1); the first line of output was 'SECRET'.",
		"Failed to read job arguments from job ad: 'SECRET'.",
		"Aborting DockerProc::StartJob: bad environment SECRET",
		"JavaProc: Args=SECRET",
		"failed to transfer https://user:SECRET@example.org/x",
		"failed to transfer https://example.org/x?signature=SECRET",
		"Authorization: Bearer eyJhbGciSECRETabcdefghijklmnop.abc-def_1",
	} {
		shown := Clean("starter", stamped+line)
		if !strings.HasPrefix(shown, stamped) || strings.Contains(shown, "SECRET") {
			t.Errorf("%q: %q", line, shown)
		}
	}
	if shown := Clean("starter", "SECRET after a line break in a variable"); shown != "" {
		t.Errorf("shown: %q", shown)
	}
}

func TestTheRestIsShown(t *testing.T) {
	for _, c := range [][2]string{{"starter", stamped + "Job 27.0 set to execute immediately"}, {"startd", stamped + "slot1: State change"},
		{"ccb", `time=2026-12-16T17:42:32Z level=INFO msg="carrier ready"`}} {
		if got := Clean(c[0], c[1]); got != c[1] {
			t.Errorf("%q", got)
		}
	}
	if got := Clean("startd", stamped+"STARTD_CRON job OWNER started. pid=742"); got != "" {
		t.Errorf("%q", got)
	}
}

func TestLinesStayLines(t *testing.T) {
	if got := Clean("startd", stamped+"a\x1b[31mb\rc"); got != stamped+"a?[31mb?c" {
		t.Errorf("%q", got)
	}
	if got := Clean("startd", stamped+strings.Repeat("x", 5000)); len(got) != longest {
		t.Errorf("%d", len(got))
	}
}

func TestWhatIsNotUTF8(t *testing.T) {
	for in, want := range map[string]string{
		"a\xffb":         "a?b",
		"a\xe2\x82b":     "a?b",
		"a\xf0\x9f\x98":  "a?",
		"a\xed\xa0\x80b": "a?b",
		"\xc0\xaf":       "?",
	} {
		if got := Clean("startd", in); got != want {
			t.Errorf("%q: %q, not %q", in, got, want)
		}
	}
}

type follow struct {
	t    *testing.T
	path string
}

func (f follow) write(text string) {
	file, err := os.OpenFile(f.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := file.WriteString(text); err != nil {
		f.t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		f.t.Fatal(err)
	}
}

func (f follow) shown(follower *Follower, now float64) []string {
	var out bytes.Buffer
	if err := follower.Show(&out, func() float64 { return now }); err != nil {
		f.t.Fatal(err)
	}
	if out.Len() == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
}

func (f follow) rename() {
	if err := os.Rename(f.path, f.path+".old"); err != nil {
		f.t.Fatal(err)
	}
}

func TestThroughRotation(t *testing.T) {
	f := follow{t, t.TempDir() + "/StarterLog.slot1_1"}
	f.write(stamped + "one\n" + stamped + "tw")
	follower := NewFollower(f.path, false)
	defer follower.Close()
	if got := f.shown(follower, 0); !slices.Equal(got, []string{"starter slot1_1: " + stamped + "one"}) {
		t.Fatalf("%q", got)
	}
	f.write("o\n" + stamped + "three\n")
	f.rename()
	f.write(stamped + "four\n")
	var want []string
	for _, n := range []string{"two", "three", "four"} {
		want = append(want, "starter slot1_1: "+stamped+n)
	}
	if got := f.shown(follower, 0); !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
	f.rename()
	if got := f.shown(follower, 0); got != nil {
		t.Fatalf("%q", got)
	}
	f.write(stamped + "five\n")
	if got := f.shown(follower, 0); !slices.Equal(got, []string{"starter slot1_1: " + stamped + "five"}) {
		t.Fatalf("%q", got)
	}
}

func TestAFloodIsCut(t *testing.T) {
	f := follow{t, t.TempDir() + "/StarterLog.slot1_1"}
	f.write(strings.Repeat(stamped+"x\n", 1000))
	follower := NewFollower(f.path, false)
	defer follower.Close()
	if got := f.shown(follower, 600); len(got) != perMinute {
		t.Fatalf("%d lines", len(got))
	}
	f.write(stamped + "y\n")
	if got := f.shown(follower, 660); !slices.Equal(got, []string{"starter slot1_1: (700 lines left out)", "starter slot1_1: " + stamped + "y"}) {
		t.Fatalf("%q", got)
	}
}

func TestFromTheEnd(t *testing.T) {
	f := follow{t, t.TempDir() + "/MasterLog"}
	f.write(stamped + "old\n")
	follower := NewFollower(f.path, true)
	defer follower.Close()
	f.write(stamped + "new\n")
	if got := f.shown(follower, 0); !slices.Equal(got, []string{"master: " + stamped + "new"}) {
		t.Fatalf("%q", got)
	}
}
