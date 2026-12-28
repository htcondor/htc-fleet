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

package vpncheck

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // below the test's directory
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// runningSince says that the processes that write the logs started at a
// time, or that none runs if it is the zero time.
func runningSince(t *testing.T, since time.Time) {
	was := started
	t.Cleanup(func() { started = was })
	started = func(string) (time.Time, bool) { return since, !since.IsZero() }
}

func TestFollowsTheBrokersLog(t *testing.T) {
	runningSince(t, time.Unix(1, 0))
	path := filepath.Join(t.TempDir(), "CcbLog")
	e := newFarEnd(path)
	defer e.log.Close()
	if e.update() {
		t.Error("connected before the log says so")
	}
	for _, c := range []struct {
		text string
		want bool
	}{{"** CCB starting", false}, {"inside CCB registered upstream", true}, {"rate limits", true},
		{"upstream registration dropped; reconnecting", false}, {"carrier session established", false},
		{"upstream registration resumed", true}, {"upstream registration dropped; reconnecting", false},
		{"upstream assigned this CCB a new tunnel contact; registrants", true}, {"** CCB starting", false}} {
		appendTo(t, path, fmt.Sprintf("time=2026-12-16T19:05:02.484Z level=INFO msg=%q pid=110\n", c.text))
		if got := e.update(); got != c.want {
			t.Errorf("%s: %v", c.text, got)
		}
	}
}

const ad = "RequestsFailed = 1\nMyAddress = \"<10.92.0.4:9618?%saddrs=10.92.0.4-9618&alias=spark&noUDP>\"\n" +
	"SharedPortCommandSinfuls = \"<10.92.0.4:9618?alias=spark>\"\n"

func sharedPort(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	before := sharedPortAd
	sharedPortAd = filepath.Join(dir, "ad")
	t.Cleanup(func() { sharedPortAd = before })
	return dir
}

func TestTheDaemonsGetTheAddressThatTheCCBGave(t *testing.T) {
	given := func(number int) string {
		return fmt.Sprintf(ad, fmt.Sprintf("CCBID=192.0.2.1:9618%%3faddrs%%3d192.0.2.1-9618%%26alias%%3dcm%%26noUDP%%26sock%%3dcollector#%d", number)+
			"&PrivNet=spark-1&")
	}
	runningSince(t, time.Unix(1, 0))
	dir := sharedPort(t)
	told := false
	pool := newPoolCCB(filepath.Join(dir, "SharedPortLog"), func() float64 { return 0 })
	pool.reload = func() { told = true }
	defer pool.log.Close()
	registered := "CCBListener: registered with CCB server cm.example.org as ccbid 192.0.2.1:9618?addrs=192.0.2.1-9618&alias=cm&noUDP&sock=collector#"
	// What the log says, the address that the daemons see, whether they can
	// be reached, whether the shared port is told
	for _, c := range []struct {
		text, ad   string
		want, told bool
	}{
		{"** condor_shared_port (CONDOR_SHARED_PORT) STARTING UP", "", false, false},
		{"CCBListener: connection to CCB server cm.example.org failed", fmt.Sprintf(ad, ""), false, false},
		{registered + "1", fmt.Sprintf(ad, ""), false, true},
		{"", given(1), true, false},
		{registered + "1", given(1), true, false},
		{registered + "12", given(1), false, true},
		{registered + "1", given(12), false, true},
		{"** condor_shared_port (CONDOR_SHARED_PORT) STARTING UP", given(1), false, false},
	} {
		appendTo(t, filepath.Join(dir, "SharedPortLog"), "12/19/26 19:45:15 "+c.text+"\n")
		if c.ad != "" {
			if err := os.WriteFile(sharedPortAd, []byte(c.ad), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		told = false
		if got := pool.update(); got != c.want || told != c.told {
			t.Errorf("%s: %v, told %v", c.text, got, told)
		}
	}
}

func TestTheSharedPortIsToldLessOften(t *testing.T) {
	runningSince(t, time.Unix(1, 0))
	dir := sharedPort(t)
	if err := os.WriteFile(sharedPortAd, []byte(fmt.Sprintf(ad, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	appendTo(t, filepath.Join(dir, "SharedPortLog"), "12/19/26 19:45:15 CCBListener: registered with CCB server cm as ccbid 192.0.2.1:9618#1\n")
	now := 0.0
	pool := newPoolCCB(filepath.Join(dir, "SharedPortLog"), func() float64 { return now })
	defer pool.log.Close()
	var told []float64
	for ; now < 400; now += 5 {
		called := false
		pool.reload = func() { called = true }
		if pool.update() {
			t.Error("reachable")
		}
		if called {
			told = append(told, now)
		}
	}
	if !slices.Equal(told, []float64{0, 30, 90, 210}) {
		t.Error(told)
	}
}

type fixed bool

func (f fixed) update() bool { return bool(f) }

type unasked struct{ t *testing.T }

func (u unasked) update() bool { u.t.Error("asked"); return true }

func TestNothingWithoutOutboundCCB(t *testing.T) {
	if c, r := check(fixed(true), unasked{t}, false); !c || r {
		t.Error(c, r)
	}
	if c, r := check(fixed(true), fixed(true), true); !c || !r {
		t.Error(c, r)
	}
}

func TestWhatADriverAnswers(t *testing.T) {
	for body, want := range map[string]bool{
		`{"Implements": ["NetworkDriver"]}`: true, `{"Implements": ["IpamDriver", "NetworkDriver"]}`: true,
		`{"Implements": ["IpamDriver"]}`: false, `{}`: false, `[]`: false,
		`{"Implements": ["NetworkDriver"]} x`: false, `nonsense`: false, `{"Implements": null}`: false,
	} {
		if got := implementsDriver([]byte(body)); got != want {
			t.Errorf("%s: %v", body, got)
		}
	}
}

func TestUnquote(t *testing.T) {
	for in, want := range map[string]string{
		"abc": "abc", "a%20b": "a b", "%3f%3D%26": "?=&", "%": "%", "%zz": "%zz", "%e2%82%ac": "\u20ac",
	} {
		if got := unquote(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestHolds(t *testing.T) {
	for _, c := range []struct {
		address, ccbid string
		want           bool
	}{{"a#1&b", "a#1", true}, {"a#12&b", "a#1", false}, {"x a#1", "a#1", true}, {"a#1 x", "a#1", true}, {"a#1\n", "a#1", true},
		{"a#1\n\n", "a#1", false}, {"a#12 a#1", "a#1", true}, {"", "a", false}} {
		if got := holds(c.address, c.ccbid); got != c.want {
			t.Errorf("%q %q: %v", c.address, c.ccbid, got)
		}
	}
}

func TestTheReport(t *testing.T) {
	before := report
	report = filepath.Join(t.TempDir(), "vpn")
	t.Cleanup(func() { report = before })
	if err := writeReport(true, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(report) //nolint:gosec // below the test's directory
	if !strings.HasPrefix(string(b), "Time = ") || !strings.HasSuffix(string(b), "\nConnected = True\nReachable = False\n") {
		t.Errorf("%q", b)
	}
}

func brokerLine(at time.Time, msg string) string {
	return fmt.Sprintf("time=%s level=INFO msg=%q pid=110\n", at.UTC().Format("2006-01-02T15:04:05.000Z"), msg)
}

func TestTheBrokersLogBeforeItWasRotated(t *testing.T) {
	began := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)
	runningSince(t, began)
	path := filepath.Join(t.TempDir(), "CcbLog")
	appendTo(t, path+".old", brokerLine(began, "** CCB starting")+brokerLine(began.Add(time.Second), "inside CCB registered upstream"))
	appendTo(t, path, brokerLine(began.Add(time.Hour), "rate limits"))
	e := newFarEnd(path)
	defer e.log.Close()
	for range 2 {
		if !e.update() {
			t.Error("not connected")
		}
	}
}

func TestWhatTheBrokerSaidBeforeItStarted(t *testing.T) {
	began := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "CcbLog")
	appendTo(t, path, brokerLine(began, "** CCB starting")+brokerLine(began.Add(time.Second), "inside CCB registered upstream"))
	runningSince(t, time.Time{})
	e := newFarEnd(path)
	defer e.log.Close()
	if e.update() {
		t.Error("connected without a broker")
	}
	runningSince(t, began.Add(time.Minute)) // started again, and has yet to say so
	if e.update() {
		t.Error("connected as the broker before")
	}
	appendTo(t, path, brokerLine(began.Add(time.Minute), "** CCB starting"))
	if e.update() {
		t.Error("connected as it starts")
	}
	appendTo(t, path, brokerLine(began.Add(61*time.Second), "inside CCB registered upstream"))
	if !e.update() {
		t.Error("not connected")
	}
}

func TestWhatTheSharedPortSaidBeforeItStarted(t *testing.T) {
	dir := sharedPort(t)
	began := time.Date(2026, 12, 19, 19, 45, 15, 0, time.Local)
	stamp := func(at time.Time) string { return at.Format("01/02/06 15:04:05 ") }
	registered := "CCBListener: registered with CCB server cm as ccbid 192.0.2.1:9618#1\n"
	appendTo(t, filepath.Join(dir, "SharedPortLog.old"), stamp(began)+registered)
	appendTo(t, filepath.Join(dir, "SharedPortLog"), stamp(began.Add(time.Hour))+"Something else\n")
	if err := os.WriteFile(sharedPortAd, []byte(fmt.Sprintf(ad, "CCBID=192.0.2.1:9618#1&")), 0o600); err != nil {
		t.Fatal(err)
	}
	runningSince(t, began.Add(-time.Minute))
	pool := newPoolCCB(filepath.Join(dir, "SharedPortLog"), func() float64 { return 0 })
	defer pool.log.Close()
	pool.reload = func() { t.Error("told") }
	if !pool.update() {
		t.Error("not reachable after the log was rotated")
	}
	runningSince(t, began.Add(time.Hour)) // started again, and has yet to register
	if pool.update() {
		t.Error("reachable at the address it had before")
	}
}

func TestWhenAProcessStarted(t *testing.T) {
	proc := t.TempDir()
	write := func(name, text string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(proc, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stat := func(ticks int) string {
		return fmt.Sprintf("7 (htc ccb) S 1 7 7 0 -1 4194560 1 0 0 0 0 0 0 0 20 0 1 0 %d 1000 100 18446744073709551615\n", ticks)
	}
	if _, ok := startedIn(proc, "htc-ccb"); ok {
		t.Error("started without /proc/stat")
	}
	write("stat", "cpu  1 2 3\nbtime 1766000000\nprocesses 9\n")
	write("7/comm", "htc-ccb\n")
	write("7/stat", stat(12345))
	write("8/comm", "htc-ccb\n")
	write("8/stat", stat(23456))
	write("9/comm", "condor_master\n")
	write("9/stat", stat(99999))
	if at, ok := startedIn(proc, "htc-ccb"); !ok || !at.Equal(time.Unix(1766000234, 560_000_000)) {
		t.Error(at, ok)
	}
	if _, ok := startedIn(proc, "condor_shared_p"); ok {
		t.Error("started")
	}
}
