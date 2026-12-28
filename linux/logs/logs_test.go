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

const stamped = "12/16/26 17:53:31 (pid:4242) "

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

func TestNobodyAndNothingOfTheirs(t *testing.T) {
	for _, c := range [][2]string{
		{"startd", "slot1_1: Remote owner is alice@chtc.wisc.edu"},
		{"startd", "slot1_1: Remote user is alice"},
		{"startd", `Job ad: User = "alice", Owner=alice`},
		{"startd", `the job's user "alice" is unknown`},
		{"starter", "About to exec docker:./analyze-patient-records.sh"},
		{"starter", "About to exec /usr/bin/python3 analyze.py --patient 1234"},
		{"starter", "FILETRANSFER: failed to transfer osdf:///chtc/staging/alice/bioproj/data.tar: not found"},
		{"starter", "Adding /home/alice/bioproj as a docker volume to mount under scratch"},
		{"starter", "Failed to open ../alice/bioproj/out.dat"},
		{"starter", "Failed to open " + htcep.Execute + "/dir_12/bioproj.dat"},
		{"starter", "Failed to open " + htcep.Logs + "/../../home/alice/bioproj"},
		{"starter", "Received the following guidance: 'bioproj'"},
		{"starter", "plugin said token=hunter2, then Bearer hunter2 and --key=AKIAIOSFODNN7HUNTER"},
		{"starter", "uploader --password hunter2 --access-key hunter2"},
		{"starter", "AWS_SECRET_ACCESS_KEY: hunter2"},
		{"container", "slot1_1 job 27.0: exited 1; image docker.io/alice/bioproj:v1"},
		{"container", "image registry.example.org:5000/alice/bioproj could not be downloaded"},
		{"master", "mail sent to alice@example.org"},
	} {
		shown := Clean(c[0], stamped+c[1])
		if !strings.HasPrefix(shown, stamped) || len(shown) == len(stamped) {
			t.Errorf("%q: %q", c[1], shown)
		}
		for _, what := range []string{"alice", "bioproj", "hunter", "HUNTER", "patient", "analyze"} {
			if strings.Contains(shown, what) {
				t.Errorf("%q in %q", what, shown)
			}
		}
	}
}

func TestWhatHTCondorSaysOfItself(t *testing.T) {
	for _, line := range []string{
		"slot1_1: Changing state and activity: Claimed/Idle -> Claimed/Busy",
		"Using config source: /etc/condor/condor_config",
		`Started DaemonCore process "/usr/sbin/condor_startd", pid and pgroup = 77`,
		"CCBListener: registered with CCB server cm.example.org as ccbid 192.0.2.1:9618?addrs=192.0.2.1-9618&alias=cm&noUDP&sock=collector#1",
		"slot1: Request accepted. Remote job ID is 27.0; N/A at 3.5 MB/s",
		"jobs must leave: the owner was active 3 s ago",
		"waiting: the owner's load is 0.5; the owner has 2 processes on the GPU",
		"Reading " + htcep.Local + "/detected.conf and " + htcep.Lib + "/gpu-args",
		`ERROR "Can't find address for collector" at line 1234 in file /var/lib/condor/x.cpp`,
	} {
		if got := Clean("startd", stamped+line); got != stamped+line {
			t.Errorf("%q", got)
		}
	}
}

func TestLinesAfterALineBreak(t *testing.T) {
	f := follow{t, t.TempDir() + "/StarterLog.slot1_1"}
	f.write(stamped + "one\n" + stamped + "Job said: x\ny\n" + stamped + "two\n")
	follower := NewFollower(f.path, false)
	defer follower.Close()
	if got := f.shown(follower, 0); !slices.Equal(got, []string{"starter slot1_1: " + stamped + "one",
		"starter slot1_1: " + stamped + "Job said: x", "starter slot1_1: (after a line break) " + stamped + "two"}) {
		t.Fatalf("%q", got)
	}
	f.write("12/16/26 17:53:31 without the starter's ID\n" + stamped + "three\n")
	if got := f.shown(follower, 0); !slices.Equal(got, []string{"starter slot1_1: (after a line break) " + stamped + "three"}) {
		t.Fatalf("%q", got)
	}
	f.write(stamped + "four\n")
	if got := f.shown(follower, 0); !slices.Equal(got, []string{"starter slot1_1: (after a line break) " + stamped + "four"}) {
		t.Fatalf("%q", got)
	}
	f.write(stamped + "Job said: ** condor_starter (CONDOR_STARTER) STARTING UP\n" + stamped + "five\n")
	if got := f.shown(follower, 0); !slices.Equal(got, []string{
		"starter slot1_1: (after a line break) " + stamped + "Job said: ** condor_starter (CONDOR_STARTER) STARTING UP",
		"starter slot1_1: (after a line break) " + stamped + "five"}) {
		t.Fatalf("%q", got)
	}
	f.write(stamped + "******************************************************\n" +
		stamped + "** condor_starter (CONDOR_STARTER) STARTING UP\n" + stamped + "six\n")
	if got := f.shown(follower, 0); !slices.Equal(got, []string{
		"starter slot1_1: (after a line break) " + stamped + "******************************************************",
		"starter slot1_1: " + stamped + "** condor_starter (CONDOR_STARTER) STARTING UP", "starter slot1_1: " + stamped + "six"}) {
		t.Fatalf("%q", got)
	}
}

func TestQuoted(t *testing.T) {
	for in, want := range map[string]string{
		"'alpha' 'beta'":          "'...' '...'",
		"'a','b','c'":             "'...','...','...'",
		"x='a', y=('b'); 'c'!":    "x='...', y=('...'); '...'!",
		"it's Bob's":              "it's Bob's",
		"'a'b 'c'":                "'a'b '...'",
		"'a''b'":                  "'a''b'",
		"'unclosed":               "'unclosed",
		"''":                      "'...'",
		"say 'a\tb' then":         "say '...' then",
		"don't 'x'":               "don't '...'",
		"[ '\u00e9t\u00e9' ]":     "[ '...' ]",
		"nothing quoted":          "nothing quoted",
		"'a' 'b' 'c' 'd' 'e' 'f'": "'...' '...' '...' '...' '...' '...'",
	} {
		if got := quoted(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestWhatIsLeftReads(t *testing.T) {
	for in, want := range map[string]string{
		"slot1_1: Remote owner is alice@chtc.wisc.edu":                      "slot1_1: Remote owner is (user)",
		"failed to transfer osdf:///chtc/staging/alice/data.tar: not found": "failed to transfer osdf://... not found",
		"Adding /home/alice/data as a docker volume":                        "Adding (path) as a docker volume",
		"About to exec docker:./analyze.sh":                                 "About to exec ...",
		"DockerProc::Remove() container 'HTCJob27_0_slot1_1_PID123'":        "DockerProc::Remove() container '...'",
		"token=hunter2, Bearer hunter2, --key hunter2":                      "token=(secret), Bearer (secret), --key (secret)",
	} {
		if got := Clean("starter", stamped+in); got != stamped+want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
