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
	"encoding/json"
	"fmt"
	"net"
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

// oldBroker is a broker that does not report its upstreams.
func oldBroker() (bool, bool) { return false, false }

// answer is what a broker answers on its socket with a reply.
func answer(t *testing.T, reply string) (registered, says bool) {
	t.Helper()
	c, broker := net.Pipe()
	got := make(chan map[string]any, 1)
	go func() {
		defer func() { _ = broker.Close() }()
		var q map[string]any
		if json.NewDecoder(broker).Decode(&q) != nil {
			q = nil
		}
		got <- q
		_, _ = broker.Write([]byte(reply))
	}()
	registered, says = exchange(c)
	_ = c.Close()
	if q := <-got; q["upstreams_only"] != true {
		t.Errorf("query %v", q)
	}
	return registered, says
}

func TestAsksTheBroker(t *testing.T) {
	for _, c := range []struct {
		reply            string
		registered, says bool
	}{
		{`{"upstreams":[{"next_hop":"ccb.example.org:9618","state":"Connected","reconnects":0}]}` + "\n", true, true},
		{`{"upstreams":[{"state":"Connected"},{"state":"Connected"}]}`, true, true},
		{`{"upstreams":[{"state":"Connected"},{"state":"Disconnected"}]}`, false, true},
		{`{"upstreams":[{"state":"Connecting"}]}`, false, true},
		{`{"upstreams":[{"state":"connected"}]}`, false, true},
		{`{"upstreams":[{}]}`, false, true},
		{`{"upstreams":[]}`, false, true},
		{`{}`, false, true},
		{`{"error":"unreadable query"}`, false, true},
		{`{"upstreams":[{"state":"Connected"}]`, false, true},
		{``, false, true},
		{`{"report":{"live":{}},"upstreams":[{"state":"Connected"}]}`, true, true},
		{`{"report":{"live":{}}}`, false, false},
	} {
		registered, says := answer(t, c.reply)
		if registered != c.registered || says != c.says {
			t.Errorf("%s: registered %v, says %v", c.reply, registered, says)
		}
	}
}

func TestABrokerThatDoesNotAnswer(t *testing.T) {
	if registered, says := askBroker(filepath.Join(t.TempDir(), "htc-ccb.top")); registered || !says {
		t.Errorf("registered %v, says %v", registered, says)
	}
}

func TestTheBrokersAnswerOverItsLog(t *testing.T) {
	began := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)
	runningSince(t, began)
	path := filepath.Join(t.TempDir(), "CcbLog")
	appendTo(t, path, brokerLine(began, "** CCB starting")+brokerLine(began.Add(time.Second), "inside CCB registered upstream"))
	e := newFarEnd(path)
	defer e.log.Close()
	registered := false
	e.ask = func() (bool, bool) { return registered, true }
	if e.update() {
		t.Error("registered when the broker says not")
	}
	appendTo(t, path, brokerLine(began.Add(time.Minute), "upstream registration dropped; reconnecting"))
	registered = true
	if !e.update() {
		t.Error("not registered when the broker says so")
	}
	e.ask = oldBroker
	if e.update() {
		t.Error("registered when the log says not")
	}
}

func TestFollowsTheBrokersLog(t *testing.T) {
	runningSince(t, time.Unix(1, 0))
	path := filepath.Join(t.TempDir(), "CcbLog")
	e := newFarEnd(path)
	e.ask = oldBroker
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

const given = "CCBID=192.0.2.1:9618%3faddrs%3d192.0.2.1-9618%26alias%3dcm%26noUDP%26sock%3dcollector#1&PrivNet=spark-1&"

// sharedPort has the shared port write its ad, with what goes into its
// address, at a time.
func sharedPort(t *testing.T, params string, at time.Time) {
	t.Helper()
	if err := os.WriteFile(sharedPortAd, []byte(fmt.Sprintf(ad, params)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sharedPortAd, at, at); err != nil {
		t.Fatal(err)
	}
}

func sharedPortAt(t *testing.T) {
	t.Helper()
	before := sharedPortAd
	sharedPortAd = filepath.Join(t.TempDir(), "ad")
	t.Cleanup(func() { sharedPortAd = before })
}

func TestTheDaemonsGetAnAddressFromTheCCB(t *testing.T) {
	began := time.Date(2026, 12, 19, 19, 45, 15, 0, time.UTC)
	runningSince(t, began)
	sharedPortAt(t)
	told := 0
	pool := newPoolCCB(func() float64 { return 0 })
	pool.reload = func() { told++ }
	// What the shared port wrote and when, whether the daemons can be
	// reached, whether the shared port is told
	for _, c := range []struct {
		params     string
		at         time.Time
		want, told bool
	}{
		{"", time.Time{}, false, true}, // nothing written
		{"", began.Add(time.Second), false, false},
		{given, began.Add(time.Minute), true, false},
		{given, began.Add(-time.Hour), false, true}, // by the shared port before
		{"CCBID=&", began.Add(time.Minute), false, false},
		{"XCCBID=a#1&", began.Add(time.Minute), false, false},
		{given, began.Add(2 * time.Minute), true, false},
	} {
		if c.at.IsZero() {
			_ = os.Remove(sharedPortAd)
		} else {
			sharedPort(t, c.params, c.at)
		}
		was := told
		if got := pool.update(); got != c.want || (told > was) != c.told {
			t.Errorf("%q at %v: %v, told %v", c.params, c.at, got, told > was)
		}
	}
	runningSince(t, time.Time{})
	if pool.update() {
		t.Error("reachable without a shared port")
	}
}

func TestTheSharedPortIsToldLessOften(t *testing.T) {
	runningSince(t, time.Unix(1, 0))
	sharedPortAt(t)
	sharedPort(t, "", time.Unix(2, 0))
	now := 0.0
	pool := newPoolCCB(func() float64 { return now })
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
	sharedPort(t, given, time.Unix(3, 0))
	if !pool.update() || pool.told != nil || pool.wait != first {
		t.Error("not as at first once reachable")
	}
}

func TestNamesCCBID(t *testing.T) {
	for address, want := range map[string]bool{
		"10.0.0.1:9618?" + given + "addrs=x": true, "10.0.0.1:9618?addrs=x&CCBID=a#1": true, "10.0.0.1:9618?CCBID=": false,
		"10.0.0.1:9618?addrs=x&alias=CCBID=a": false, "10.0.0.1:9618": false, "CCBID=a#1": false,
	} {
		if got := namesCCBID(address); got != want {
			t.Errorf("%q: %v", address, got)
		}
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
	e.ask = oldBroker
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
	e.ask = oldBroker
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
