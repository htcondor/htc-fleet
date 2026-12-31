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

package ownerprobe

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/internal/lending"
	"github.com/htcondor/htc-fleet/linux/htcep"
)

var (
	none = value{}
	cst  = int64(-6 * 3600)
	cdt  = int64(-5 * 3600)
)

const nights = "Mon-Fri 18:00-08:00, Sat-Sun"

func testLimits(more ...string) map[string]string {
	out := map[string]string{"IDLE_SECONDS": "900", "OWNER_DISK_MB": "1000", "START_FREE_MB": "300", "EVICT_FREE_MB": "200",
		"HURRY_FREE_MB": "100"}
	for i := 0; i+1 < len(more); i += 2 {
		out[more[i]] = more[i+1]
	}
	return out
}

// away is the watcher's report of an owner who is away, with changes.
func away(changes map[string]value) map[string]value {
	out := map[string]value{"OwnerPaused": boolValue(false), "OwnerIdleSeconds": wholeValue(1000), "OwnerGpuProcs": wholeValue(0),
		"OwnerLoad": decimalValue(0.5), "HostMemAvailableMb": wholeValue(5000)}
	for k, v := range changes {
		out[k] = v
	}
	return out
}

func r(category, text string) htcep.Reason { return htcep.Reason{Category: category, Text: text} }

// at is the seconds since 1970 at a local time in the week of Monday 21
// December 2026.
func at(day, hour, minute int, offset int64) float64 {
	return float64(time.Date(2026, 12, 21+day, hour, minute, 0, 0, time.FixedZone("", int(offset))).Unix())
}

// args are what decide and reasons take besides the report.
type args struct {
	disk      int64
	fault     string
	draining  bool
	limits    map[string]string
	connected bool
	now       float64
}

func defaults() args {
	return args{disk: 5000, limits: testLimits(), connected: true, now: at(0, 12, 0, cst)}
}

func (a args) reasons(t *testing.T, seen map[string]value) ([]htcep.Reason, []htcep.Reason) {
	t.Helper()
	leave, wait, err := reasons(seen, a.disk, a.fault, a.draining, a.limits, a.connected, a.now)
	if err != nil {
		t.Fatal(err)
	}
	return leave, wait
}

func (a args) decide(t *testing.T, seen map[string]value) decision {
	t.Helper()
	d, err := decide(seen, a.disk, a.fault, a.draining, a.limits, a.connected, a.now)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// The hours when the machine is lent, HTC_EP_LENDING_HOURS.

func hoursReasons(t *testing.T, now float64, hours *string, offset value, changes map[string]value) ([]htcep.Reason, []htcep.Reason) {
	t.Helper()
	a := defaults()
	a.now = now
	if hours != nil {
		a.limits = testLimits("LENDING_HOURS", *hours)
	}
	if changes == nil {
		changes = map[string]value{}
	}
	changes["HostUtcOffset"] = offset
	return a.reasons(t, away(changes))
}

func ptr(s string) *string { return &s }

func TestMinuteOfWeek(t *testing.T) {
	for _, c := range []struct {
		local float64
		want  int
	}{
		{0, 3 * lending.Day}, // Thursday 1 January 1970, 00:00
		{at(0, 0, 0, 0), 0},
		{at(6, 23, 59, 0), lending.Week - 1},
		{at(0, 18, 30, 0) + 59, 18*60 + 30},
		{at(0, 18, 30, 0) - 3e-7, 18*60 + 29},
		{-1, 3*lending.Day - 1},
	} {
		if got := minuteOfWeek(c.local); got != c.want {
			t.Errorf("minuteOfWeek(%v) = %d; want %d", c.local, got, c.want)
		}
	}
}

func TestAtTheEdges(t *testing.T) {
	outside := r("schedule", "outside the hours this machine is lent, until Mon 18:00")
	for _, c := range []struct {
		now   float64
		leave []htcep.Reason
	}{
		{at(0, 17, 59, cst), []htcep.Reason{outside}}, {at(0, 18, 0, cst), nil}, {at(1, 7, 59, cst), nil},
		{at(1, 8, 0, cst), []htcep.Reason{r("schedule", "outside the hours this machine is lent, until Tue 18:00")}},
		{at(4, 18, 0, cst), nil}, {at(6, 23, 59, cst), nil}, {at(7, 0, 0, cst), []htcep.Reason{outside}},
	} {
		leave, wait := hoursReasons(t, c.now, ptr(nights), wholeValue(cst), nil)
		if !reflect.DeepEqual(leave, c.leave) || wait != nil {
			t.Errorf("at %v: %v, %v; want %v", time.Unix(int64(c.now), 0).UTC(), leave, wait, c.leave)
		}
	}
}

func TestPastMidnightIntoMonday(t *testing.T) {
	for _, c := range []struct {
		now    float64
		inside bool
	}{{at(6, 21, 59, cst), false}, {at(6, 22, 0, cst), true}, {at(7, 5, 59, cst), true}, {at(7, 6, 0, cst), false}} {
		leave, _ := hoursReasons(t, c.now, ptr("Sun 22:00-06:00"), wholeValue(cst), nil)
		if (len(leave) == 0) != c.inside {
			t.Errorf("at %v: %v", c.now, leave)
		}
	}
	leave, _ := hoursReasons(t, at(7, 6, 0, cst), ptr("Sun 22:00-06:00"), wholeValue(cst), nil)
	if leave[0].Text != "outside the hours this machine is lent, until Sun 22:00" {
		t.Errorf("%q", leave[0].Text)
	}
}

func TestInTheMachinesTimeZone(t *testing.T) {
	// 17:30 in Chicago is 23:30 in UTC, which is outside.
	leave, _ := hoursReasons(t, at(0, 23, 30, 0), ptr(nights), wholeValue(cst), nil)
	if len(leave) == 0 || leave[0].Category != "schedule" {
		t.Errorf("in Chicago: %v", leave)
	}
	if leave, _ := hoursReasons(t, at(0, 23, 30, 0), ptr(nights), wholeValue(0), nil); leave != nil {
		t.Errorf("in UTC: %v", leave)
	}
}

func TestWhenTheClocksChange(t *testing.T) {
	zone, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip(err)
	}
	offset := func(now float64) int64 {
		_, o := time.Unix(int64(now), 0).In(zone).Zone()
		return int64(o)
	}
	utc := func(s string) float64 {
		when, err := time.Parse("2006-01-02T15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return float64(when.Unix())
	}
	// The clocks go forward on Sunday 8 March 2026 at 2:00 and back on
	// Sunday 1 November at 2:00.
	for _, c := range []struct {
		utc  string
		want int64
	}{{"2026-03-08T07:59", cst}, {"2026-03-08T08:00", cdt}, {"2026-11-01T06:59", cdt}, {"2026-11-01T07:00", cst}} {
		if got := offset(utc(c.utc)); got != c.want {
			t.Errorf("%s: %d, want %d", c.utc, got, c.want)
		}
	}
	// 14:30 UTC is 8:30 in winter and 9:30 in summer.
	for _, c := range []struct {
		utc    string
		inside bool
	}{{"2026-03-07T14:30", false}, {"2026-03-09T14:30", true}, {"2026-10-31T14:30", true}, {"2026-11-02T14:30", false}} {
		now := utc(c.utc)
		leave, _ := hoursReasons(t, now, ptr("Mon-Sun 09:00-17:00"), wholeValue(offset(now)), nil)
		if (len(leave) == 0) != c.inside {
			t.Errorf("%s: %v", c.utc, leave)
		}
	}
}

func TestNoHoursIsEveryHour(t *testing.T) {
	for _, hours := range []*string{nil, ptr(""), ptr("  ")} {
		if leave, wait := hoursReasons(t, at(0, 12, 0, cst), hours, none, nil); leave != nil || wait != nil {
			t.Errorf("%v: %v, %v", hours, leave, wait)
		}
	}
}

func TestNever(t *testing.T) {
	leave, _ := hoursReasons(t, at(0, 12, 0, cst), ptr("never"), wholeValue(cst), nil)
	if !reflect.DeepEqual(leave, []htcep.Reason{r("schedule", "this machine is never lent")}) {
		t.Errorf("%v", leave)
	}
}

func TestFailsSafe(t *testing.T) {
	leave, _ := hoursReasons(t, at(0, 20, 0, cst), ptr("Mon-Fry"), wholeValue(cst), nil)
	want := []htcep.Reason{r("fault", `HTC_EP_LENDING_HOURS cannot be read: "Fry" is not a day; write Mon, Tue, Wed, Thu, Fri, Sat or Sun`)}
	if !reflect.DeepEqual(leave, want) {
		t.Errorf("%v", leave)
	}
	leave, _ = hoursReasons(t, at(0, 20, 0, cst), ptr(nights), none, nil)
	if !reflect.DeepEqual(leave, []htcep.Reason{r("unseen", "the machine's local time cannot be seen")}) {
		t.Errorf("%v", leave)
	}
}

func TestDecidedByTheHours(t *testing.T) {
	a := defaults()
	a.limits = testLimits("LENDING_HOURS", nights)
	a.now = at(2, 12, 0, cst)
	seen := away(map[string]value{"HostUtcOffset": wholeValue(cst)})
	want := decision{mustLeave: true, why: "outside the hours this machine is lent, until Wed 18:00"}
	if got := a.decide(t, seen); got != want {
		t.Errorf("%+v, want %+v", got, want)
	}
	a.now = at(2, 20, 0, cst)
	if !a.decide(t, seen).mayStart {
		t.Error("no job may start in the hours")
	}
}

func TestATimeThatCannotBeToldIsUnseen(t *testing.T) {
	if got := outsideHours(nights, decimalValue(math.Inf(1)), 0); got == nil || got.Category != "unseen" {
		t.Errorf("%v", got)
	}
}

func TestWhatDecidesTheStateInTheHours(t *testing.T) {
	leave, wait := hoursReasons(t, at(0, 12, 0, cst), ptr(nights), wholeValue(cst), map[string]value{"OwnerIdleSeconds": wholeValue(120)})
	if got := blockedBy(leave, wait); !reflect.DeepEqual(got, []string{"schedule", "owner"}) {
		t.Errorf("%v", got)
	}
	if got := htcep.FirstBlocked(append(leave, wait...)); !reflect.DeepEqual(got,
		[]htcep.Reason{r("schedule", "outside the hours this machine is lent, until Mon 18:00")}) {
		t.Errorf("%v", got)
	}
	leave, wait = hoursReasons(t, at(0, 12, 0, cst), ptr(nights), wholeValue(cst), map[string]value{"OwnerLoad": none})
	if got := htcep.FirstBlocked(append(leave, wait...)); !reflect.DeepEqual(got, []htcep.Reason{r("unseen", "the owner's load is unknown")}) {
		t.Errorf("%v", got)
	}
}

func TestTheOffsetFromTheWatch(t *testing.T) {
	text := "OwnerPaused = False\nOwnerIdleSeconds = 70\nOwnerGpuProcs = 0\nOwnerLoad = 0.1\nHostUtcOffset = -21600\nTime = 100\n"
	if got := seenByWatch(text, true)["HostUtcOffset"]; got != wholeValue(-21600) {
		t.Errorf("%v", got)
	}
}

// The decisions.

func TestAway(t *testing.T) {
	want := decision{mayStart: true, why: "idle for 16 min, load 0.5, 5000 MB of memory and 5000 MB of disk free"}
	if got := defaults().decide(t, away(nil)); got != want {
		t.Errorf("%+v", got)
	}
}

// change is a change to the report, or to what decide takes besides.
type change struct {
	seen map[string]value
	args func(*args)
}

func seen(name string, v value) change { return change{seen: map[string]value{name: v}} }

func with(f func(*args)) change { return change{args: f} }

func (c change) apply() (args, map[string]value) {
	a := defaults()
	if c.args != nil {
		c.args(&a)
	}
	return a, away(c.seen)
}

func TestWhatKeepsJobsWaiting(t *testing.T) {
	for _, c := range []struct {
		change change
		why    string
	}{
		{seen("OwnerIdleSeconds", wholeValue(900)), "active 15 min ago"}, {seen("OwnerIdleSeconds", wholeValue(60)), "active 1 min ago"},
		{seen("OwnerLoad", decimalValue(2.1)), "load is 2.1"}, {seen("OwnerLoad", none), "load is unknown"},
		{seen("HostMemAvailableMb", wholeValue(300)), "300 MB of memory"}, {seen("HostMemAvailableMb", wholeValue(200)), "200 MB of memory"},
		{seen("HostMemAvailableMb", none), "memory is unknown"}, {with(func(a *args) { a.draining = true }), "no more jobs"},
		{with(func(a *args) { a.connected = false }), "no connection"}, {seen("NetworkMetered", boolValue(true)), "the network is metered"},
	} {
		a, s := c.change.apply()
		d := a.decide(t, s)
		if d.mayStart || d.mustLeave || d.mustDie || !strings.Contains(d.why, c.why) {
			t.Errorf("%v: %+v", c.why, d)
		}
	}
}

func TestWhatMakesJobsLeave(t *testing.T) {
	for _, c := range []struct {
		change change
		why    string
	}{
		{seen("OwnerIdleSeconds", wholeValue(59)), "active 59 s ago"}, {seen("OwnerIdleSeconds", none), "cannot be seen"},
		{seen("OwnerGpuProcs", wholeValue(2)), "2 processes"}, {seen("OwnerGpuProcs", none), "cannot be seen"},
		{seen("OwnerPaused", boolValue(true)), "paused"}, {seen("OwnerPaused", none), "cannot be seen"},
		{seen("OwnerOnBattery", boolValue(true)), "battery"},
		{seen("HostMemAvailableMb", wholeValue(199)), "199 MB of memory"}, {with(func(a *args) { a.disk = 1000 }), "1000 MB of disk"},
		{with(func(a *args) { a.fault = "there is no network x" }), "no network x"},
		{with(func(a *args) { a.limits = map[string]string{} }), "not configured"},
	} {
		a, s := c.change.apply()
		d := a.decide(t, s)
		if d.mayStart || !d.mustLeave || d.mustDie || !strings.Contains(d.why, c.why) {
			t.Errorf("%v: %+v", c.why, d)
		}
	}
}

func TestANetworkNotKnownToBeMeteredIsNot(t *testing.T) {
	for _, metered := range []value{boolValue(false), none} {
		if !defaults().decide(t, away(map[string]value{"NetworkMetered": metered})).mayStart {
			t.Errorf("%v", metered)
		}
	}
}

func TestWhatTheCacheMayStillTakeIsNotTheOwners(t *testing.T) {
	a := defaults()
	a.limits = testLimits("OWNER_DISK_MB", "3000", "CACHE_DISK_MB", "2000")
	a.disk = 1001
	if !a.decide(t, away(nil)).mayStart {
		t.Error("1001 MB")
	}
	a.disk = 1000
	if !a.decide(t, away(nil)).mustLeave {
		t.Error("1000 MB")
	}
	a.limits["CACHE_DISK_MB"] = "lots"
	if _, err := decide(away(nil), a.disk, a.fault, a.draining, a.limits, a.connected, a.now); err == nil {
		t.Error("CACHE_DISK_MB that is not a number was read")
	}
}

func TestCategories(t *testing.T) {
	blocked := func(c change) []string {
		a, s := c.apply()
		return blockedBy(a.reasons(t, s))
	}
	if got := blocked(change{}); len(got) != 0 {
		t.Errorf("%v", got)
	}
	both := func(a, b change) change {
		out := change{seen: map[string]value{}, args: func(x *args) {
			if a.args != nil {
				a.args(x)
			}
			if b.args != nil {
				b.args(x)
			}
		}}
		for k, v := range a.seen {
			out.seen[k] = v
		}
		for k, v := range b.seen {
			out.seen[k] = v
		}
		return out
	}
	for _, c := range []struct {
		change change
		want   []string
	}{
		{both(seen("OwnerIdleSeconds", wholeValue(30)), seen("OwnerGpuProcs", wholeValue(1))), []string{"owner"}},
		{seen("OwnerPaused", boolValue(true)), []string{"owner"}},
		{both(seen("OwnerIdleSeconds", none), seen("OwnerLoad", none)), []string{"unseen"}},
		{seen("HostMemAvailableMb", wholeValue(250)), []string{"memory"}},
		{with(func(a *args) { a.disk = 10 }), []string{"disk"}},
		{seen("OwnerLoad", decimalValue(3.0)), []string{"load"}},
		{with(func(a *args) { a.fault = "no network x" }), []string{"fault"}},
		{with(func(a *args) { a.connected = false }), []string{"vpn"}},
		{with(func(a *args) { a.draining = true }), []string{"draining"}},
		{with(func(a *args) { a.limits = map[string]string{} }), []string{"fault"}},
		{seen("NetworkMetered", boolValue(true)), []string{"metered"}},
		{both(seen("NetworkMetered", boolValue(true)), seen("OwnerOnBattery", boolValue(true))), []string{"owner", "metered"}},
		{both(both(seen("OwnerIdleSeconds", wholeValue(120)), seen("HostMemAvailableMb", wholeValue(150))),
			with(func(a *args) { a.draining = true })), []string{"memory", "owner", "draining"}},
	} {
		if got := blocked(c.change); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: %v, want %v", c.change.seen, got, c.want)
		}
	}
}

func TestWhatDecidesTheState(t *testing.T) {
	first := func(c change) []htcep.Reason {
		a, s := c.apply()
		leave, wait := a.reasons(t, s)
		return htcep.FirstBlocked(append(leave, wait...))
	}
	if got := first(change{}); got != nil {
		t.Errorf("%v", got)
	}
	for _, c := range []struct {
		change change
		want   []htcep.Reason
	}{
		{change{seen: map[string]value{"OwnerIdleSeconds": wholeValue(120), "HostMemAvailableMb": wholeValue(250)}},
			[]htcep.Reason{r("owner", "the owner was active 2 min ago"), r("memory", "only 250 MB of memory are free")}},
		{change{seen: map[string]value{"OwnerIdleSeconds": wholeValue(120)}, args: func(a *args) { a.draining = true }},
			[]htcep.Reason{r("draining", "no more jobs are wanted")}},
		{change{seen: map[string]value{"OwnerLoad": none}, args: func(a *args) { a.draining, a.fault = true, "no network x" }},
			[]htcep.Reason{r("fault", "no network x"), r("unseen", "the owner's load is unknown")}},
	} {
		if got := first(c.change); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v", got)
		}
	}
}

func TestOwnerBack(t *testing.T) {
	back := func(c change) bool {
		a, s := c.apply()
		a.draining = false
		leave, _ := a.reasons(t, s)
		return ownerBack(leave)
	}
	if back(change{}) {
		t.Error("back while away")
	}
	for _, c := range []change{seen("OwnerIdleSeconds", wholeValue(59)), seen("OwnerIdleSeconds", none),
		seen("OwnerGpuProcs", wholeValue(1)), seen("OwnerPaused", boolValue(true)), seen("OwnerOnBattery", boolValue(true))} {
		if !back(c) {
			t.Errorf("not back: %v", c.seen)
		}
	}
	// Not the owner's: waiting for the owner to stay away, or what jobs must
	// leave for otherwise.
	for _, c := range []change{seen("OwnerIdleSeconds", wholeValue(120)), seen("OwnerLoad", decimalValue(3.0)),
		seen("HostMemAvailableMb", wholeValue(150)), with(func(a *args) { a.disk = 10 }),
		with(func(a *args) { a.fault = "no network x" })} {
		if back(c) {
			t.Errorf("back: %v", c.seen)
		}
	}
}

func TestWhatKillsJobs(t *testing.T) {
	d := defaults().decide(t, away(map[string]value{"HostMemAvailableMb": wholeValue(99)}))
	if d.mayStart || !d.mustLeave || !d.mustDie {
		t.Errorf("%+v", d)
	}
}

func TestJobsThatMustDieMustLeave(t *testing.T) {
	a := defaults()
	a.limits = testLimits("EVICT_FREE_MB", "100", "HURRY_FREE_MB", "200")
	d := a.decide(t, away(map[string]value{"HostMemAvailableMb": wholeValue(150)}))
	if d.mayStart || !d.mustLeave || !d.mustDie || d.why != "only 150 MB of memory are free" {
		t.Errorf("%+v", d)
	}
}

func TestAnOldReportSaysNothing(t *testing.T) {
	text := "OwnerPaused = False\nOwnerIdleSeconds = 70\nOwnerGpuProcs = undefined\nOwnerLoad = 0.1\nTime = 100\n"
	for _, c := range []struct {
		fresh bool
		want  []value
	}{
		{true, []value{boolValue(false), wholeValue(70), none, decimalValue(0.1), none, none, none, none, none, none, none}},
		{false, []value{none, none, none, none, none, none, none, none, none, none, none}},
	} {
		got := seenByWatch(text, c.fresh)
		for i, name := range fromWatch {
			if got[name] != c.want[i] {
				t.Errorf("fresh %v: %s = %v, want %v", c.fresh, name, got[name], c.want[i])
			}
		}
	}
}

func TestOutput(t *testing.T) {
	a := defaults()
	s := away(map[string]value{"OwnerIdleSeconds": wholeValue(120), "HostUtcOffset": wholeValue(cst)})
	leave, wait := a.reasons(t, s)
	got := output(s, a.disk, sifRoom{full: true, jobs: []string{"ap1#12.0#1", "ap2#7.3#2"}}, a.decide(t, s), leave, wait, 1766340000.5)
	want := "OwnerPaused = False\nOwnerIdleSeconds = 120\nOwnerGpuProcs = 0\nOwnerLoad = 0.5\nHostMemAvailableMb = 5000\n" +
		"OwnerOnBattery = undefined\nNetworkMetered = undefined\nHostUtcOffset = -21600\nOwnerGPUIdleSeconds = undefined\n" +
		"GPUMeasurementOK = undefined\nOwnerFullScreen = undefined\nHostDiskFreeMb = 5000\n" +
		"SIFDiskFull = True\nLeavingJobs = \"ap1#12.0#1 ap2#7.3#2\"\n" +
		"JobsMayStart = False\nJobsMustLeave = False\nOwnerBack = False\nJobsMustDie = False\n" +
		"JobsReason = \"the owner was active 2 min ago\"\nJobsBlockedBy = \"owner\"\n" +
		"JobsBlockedReason = \"the owner was active 2 min ago\"\nJobsDecidedAt = 1766340000\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestTheLogSaysWhatChanged(t *testing.T) {
	may := decision{mayStart: true, why: "idle for 16 min"}
	leave := decision{mustLeave: true, why: "the owner was active 3 s ago"}
	wait := decision{why: "the network is metered"}
	for _, c := range []struct {
		log  string
		d    decision
		want string
	}{
		{"", may, "jobs may start: idle for 16 min"},
		{"12/16/26 17:53:31 jobs may start: idle for 15 min\n", may, ""},
		{"12/16/26 17:53:31 jobs may start: x\n12/16/26 17:53:36 jobs must leave: y\n", may, "jobs may start: idle for 16 min"},
		{"12/16/26 17:53:31 jobs may start: x\n", leave, "jobs must leave: the owner was active 3 s ago"},
		{"12/16/26 17:53:31 no job may start: x", wait, ""},
		{"jobs may start: x\n", may, "jobs may start: idle for 16 min"}, // not after a time
		{"x\n12/16/26 17:53:31 jobs may start: x\n", may, ""},           // the tail of a log
		{"", decision{mustLeave: true, why: strings.Repeat("y", 2*mostText)}, "jobs must leave: " + strings.Repeat("y", mostText-3) + "..."},
	} {
		if got := logLine(c.log, c.d); got != c.want {
			t.Errorf("%q, %+v: %q, want %q", c.log, c.d, got, c.want)
		}
	}
}

func TestAnswer(t *testing.T) {
	in := inputs{
		seen: away(map[string]value{"HostUtcOffset": wholeValue(cst)}), disk: 5000,
		env:   testLimits("JOB_NETWORK", "vpn"),
		fault: func(string) string { return "" },
		vpn:   "Time = 1\nConnected = True\n",
		now:   at(0, 12, 0, cst),
	}
	out, d, err := answer(in)
	if err != nil || !d.mayStart || !strings.Contains(out, "JobsMayStart = True\n") || !strings.HasSuffix(out, "\n-\n") ||
		strings.Contains(out, "GpuJobs") {
		t.Errorf("%q, %+v, %v", out, d, err)
	}
	in.vpn = "Connected = True\n"
	if _, d, _ := answer(in); d.why != "the VPN has no connection to its other end" {
		t.Errorf("not connected: %+v", d)
	}
	in.env["JOB_NETWORK"] = "bogus"
	if _, d, _ := answer(in); !d.mustLeave || d.why != "this machine is not configured" {
		t.Errorf("no network: %+v", d)
	}
}

// TestJoinWithin: only whole words are joined, as many as fit, so that no
// GlobalJobId in LeavingJobs is cut short.
func TestJoinWithin(t *testing.T) {
	for _, c := range []struct {
		words []string
		most  int
		want  string
	}{
		{nil, 10, ""},
		{[]string{"abc", "de"}, 6, "abc de"},
		{[]string{"abc", "de"}, 5, "abc"},
		{[]string{"abcdef", "de"}, 5, ""},
		{[]string{"a", "b", "c"}, 3, "a b"},
	} {
		if got := joinWithin(c.words, c.most); got != c.want {
			t.Errorf("%q in %d: %q", c.words, c.most, got)
		}
	}
	long := strings.Repeat("x", 60) + "#1.0#1"
	if got := joinWithin(slices.Repeat([]string{long}, 40), mostText); len(got) > mostText || len(got)%(len(long)+1) != len(long) {
		t.Errorf("%d bytes", len(got))
	}
}

func TestReasonsAreClassAdStrings(t *testing.T) {
	a := defaults()
	a.limits = testLimits("LENDING_HOURS", "Mon-Fry")
	s := away(map[string]value{"HostUtcOffset": wholeValue(cst)})
	leave, wait := a.reasons(t, s)
	got := output(s, a.disk, sifRoom{}, a.decide(t, s), leave, wait, 1766340000.5)
	want := `JobsReason = "HTC_EP_LENDING_HOURS cannot be read: 'Fry' is not a day; write Mon, Tue, Wed, Thu, Fri, Sat or Sun"` + "\n"
	if !strings.Contains(got, want) {
		t.Errorf("got\n%s\nwant a line\n%s", got, want)
	}
	for _, c := range []struct{ text, want string }{
		{`a "b" c\d`, `a 'b' c/d`},
		{"a\nb\tc\x7f", "a b c "},
		{"\xff", "?"},
		{strings.Repeat("x", mostText), strings.Repeat("x", mostText)},
		{strings.Repeat("x", mostText+1), strings.Repeat("x", mostText-3) + "..."},
		{strings.Repeat("x", mostText-4) + "ééé", strings.Repeat("x", mostText-4) + "..."},
	} {
		if got := classAdString(c.text); got != c.want {
			t.Errorf("%q: %q, want %q", c.text, got, c.want)
		}
	}
}

// probe runs Main, and is its exit status and what it printed.
func probe(t *testing.T) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stdout
	os.Stdout = w
	code := Main(nil)
	os.Stdout = was
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return code, string(out)
}

func TestAProbeThatCannotDecideSaysJobsMustLeave(t *testing.T) {
	was := diskFree
	defer func() { diskFree = was }()
	for _, c := range []struct {
		name string
		disk func() (int64, error)
		env  map[string]string
		want string
	}{
		{"no disk", func() (int64, error) { return 0, errors.New("statvfs /: input/output error") }, nil,
			"statvfs /: input/output error"},
		{"a panic", func() (int64, error) { panic("index out of range") }, nil, "index out of range"},
		{"a cache that cannot be read", func() (int64, error) { return 5000, nil }, testLimits("CACHE_DISK_MB", "1e3"),
			`CACHE_DISK_MB '1e3' is not a whole number`},
	} {
		t.Run(c.name, func(t *testing.T) {
			diskFree = c.disk
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			began := time.Now().Unix()
			code, out := probe(t)
			if code != 1 {
				t.Errorf("exit %d", code)
			}
			for _, line := range []string{"JobsMayStart = False\n", "JobsMustLeave = True\n", "JobsBlockedBy = \"fault\"\n",
				"JobsReason = \"the owner probe cannot decide: " + c.want + "\"\n"} {
				if !strings.Contains(out, line) {
					t.Errorf("no line %q in\n%s", line, out)
				}
			}
			var at int64
			_, last, _ := strings.Cut(out, "JobsDecidedAt = ")
			if _, err := fmt.Sscanf(last, "%d\n-\n", &at); err != nil ||
				at < began || at > time.Now().Unix() || !strings.HasSuffix(out, "\n-\n") {
				t.Errorf("JobsDecidedAt %d, %v in\n%s", at, err, out)
			}
		})
	}
}

func TestAFaultThatCannotBeToldKeepsTheLastAnswerForAWhile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault")
	const slow = "Docker does not answer"
	for _, c := range []struct {
		why   string
		known bool
		now   float64
		want  string
	}{
		{slow, false, 0, slow}, // nothing known yet
		{"", true, 5, ""},
		{slow, false, 10, ""},
		{slow, false, 15, ""},
		{slow, false, 20, slow}, // a third run that cannot tell
		{"there is no network chtc-jobs", true, 25, "there is no network chtc-jobs"},
		{slow, false, 30, "there is no network chtc-jobs"},
		{"", true, 35, ""},
		{slow, false, 66, slow}, // too long after
	} {
		if got := steadyFault(path, c.why, c.known, c.now); got != c.want {
			t.Errorf("at %v: %q, want %q", c.now, got, c.want)
		}
	}
	if got := steadyFault(filepath.Join(t.TempDir(), "missing", "fault"), slow, false, 0); got != slow {
		t.Errorf("without a place to keep it: %q", got)
	}
}

// gpuSeen is Windows' report of an owner who leaves the GPU alone.
func gpuSeen(changes map[string]value) map[string]value {
	out := map[string]value{"OwnerGPUIdleSeconds": wholeValue(5000), "GPUMeasurementOK": boolValue(true),
		"OwnerFullScreen": boolValue(false)}
	for k, v := range changes {
		out[k] = v
	}
	return out
}

type gpuAnswer struct {
	start, leave bool
	why          string
}

func gpuJobsOf(seen map[string]value, limits map[string]string, broken string) gpuAnswer {
	start, leave, why := gpuJobs(seen, limits, broken)
	return gpuAnswer{start, leave, why}
}

// In WSL, jobs with the GPU that Windows lends wait for Windows to say the
// owner leaves it free. What cannot be seen counts as use.
func TestWhatCannotBeSeenOfTheGPUCountsAsUse(t *testing.T) {
	limits := map[string]string{"IDLE_SECONDS": "900"}
	unseen := gpuAnswer{false, true, "the owner's use of the GPU cannot be seen"}
	for _, change := range []map[string]value{
		{"OwnerGPUIdleSeconds": none, "GPUMeasurementOK": none, "OwnerFullScreen": none},
		{"GPUMeasurementOK": none}, {"GPUMeasurementOK": boolValue(false)}, {"OwnerGPUIdleSeconds": none},
		{"OwnerFullScreen": none},
	} {
		if got := gpuJobsOf(gpuSeen(change), limits, ""); got != unseen {
			t.Errorf("%v: %+v", change, got)
		}
	}
	seen := gpuSeen(map[string]value{"GPUMeasurementOK": boolValue(false), "GPUMeasurementReason": {text: "the PC has 2 NVIDIA GPUs"}})
	if got := gpuJobsOf(seen, limits, ""); got != (gpuAnswer{false, true, "the owner's use of the GPU cannot be seen: the PC has 2 NVIDIA GPUs"}) {
		t.Errorf("%+v", got)
	}
}

func TestTheOwnersUseOfTheGPU(t *testing.T) {
	limits := map[string]string{"IDLE_SECONDS": "900"}
	for _, c := range []struct {
		idle int64
		want gpuAnswer
	}{
		{10, gpuAnswer{false, true, "the owner used the GPU 10 s ago"}},
		{59, gpuAnswer{false, true, "the owner used the GPU 59 s ago"}},
		{60, gpuAnswer{false, false, "the owner used the GPU 1 min ago"}},
		{899, gpuAnswer{false, false, "the owner used the GPU 14 min ago"}},
		{900, gpuAnswer{true, false, "the owner has not used the GPU for 15 min"}},
	} {
		if got := gpuJobsOf(gpuSeen(map[string]value{"OwnerGPUIdleSeconds": wholeValue(c.idle)}), limits, ""); got != c.want {
			t.Errorf("%d: %+v", c.idle, got)
		}
	}
	if got := gpuJobsOf(gpuSeen(nil), map[string]string{}, ""); got.start || !got.leave {
		t.Errorf("not configured: %+v", got)
	}
	// A program full screen keeps jobs with the GPU from starting; htc-wsl's
	// idle time, which it resets, makes them leave.
	if got := gpuJobsOf(gpuSeen(map[string]value{"OwnerFullScreen": boolValue(true)}), limits, ""); got != (gpuAnswer{false, false, "a program is full screen on Windows"}) {
		t.Errorf("full screen: %+v", got)
	}
	if got := gpuJobsOf(gpuSeen(nil), limits, "a job's container does not see the GPU"); got != (gpuAnswer{false, true, "a job's container does not see the GPU"}) {
		t.Errorf("dropped: %+v", got)
	}
}

func TestOnlyWhereTheGPUIsSharedDoJobsWithItWait(t *testing.T) {
	in := inputs{
		seen: away(map[string]value{"OwnerIdleSeconds": wholeValue(4000)}), disk: 5000,
		env:   testLimits("JOB_NETWORK", "none"),
		fault: func(string) string { return "" },
		now:   at(0, 12, 0, cst),
	}
	out, _, err := answer(in)
	if err != nil || strings.Contains(out, "GpuJobs") || !strings.HasSuffix(out, "\n-\n") {
		t.Errorf("not shared: %q, %v", out, err)
	}
	in.gpu = true
	out, _, _ = answer(in)
	if !strings.HasSuffix(out, "GpuJobsMayStart = False\nGpuJobsMustLeave = True\nGpuJobsReason = \"the owner's use of the GPU cannot be seen\"\n-\n") ||
		!strings.Contains(out, "JobsMayStart = True\n") {
		t.Errorf("jobs without the GPU run: %q", out)
	}
	report := "OwnerGPUIdleSeconds = 1000\nGPUMeasurementOK = False\nGPUMeasurementReason = a \"quoted\" \\ reason\nTime = 1\n"
	in.seen = seenByWatch(report, true)
	out, _, _ = answer(in)
	if !strings.Contains(out, "\nGpuJobsReason = \"the owner's use of the GPU cannot be seen: a 'quoted' / reason\"\n") ||
		strings.Contains(out, "GPUMeasurementReason") {
		t.Errorf("Windows says why: %q", out)
	}
	in.seen = seenByWatch("OwnerGPUIdleSeconds = 1000\nGPUMeasurementOK = True\nOwnerFullScreen = False\n", true)
	out, _, _ = answer(in)
	if !strings.Contains(out, "GpuJobsMayStart = True\nGpuJobsMustLeave = False\n") || !strings.Contains(out, "\nOwnerFullScreen = False\n") {
		t.Errorf("free: %q", out)
	}
	in.broken = "a job's container does not see the GPU"
	out, _, _ = answer(in)
	if !strings.Contains(out, "GpuJobsMayStart = False\nGpuJobsMustLeave = True\nGpuJobsReason = \"a job's container does not see the GPU\"\n") {
		t.Errorf("dropped: %q", out)
	}
}

// A session that htc-wsl cannot see keeps jobs off as unseen, not as the
// owner, and JobsReason names it; an older htc-wsl says only that the
// activity cannot be seen, and the reason means nothing beside a known idle
// time.
func TestWindowsSaysWhatCannotBeSeen(t *testing.T) {
	in := inputs{
		disk:  5000,
		env:   testLimits("JOB_NETWORK", "nat"),
		fault: func(string) string { return "" },
		now:   at(0, 12, 0, cst),
	}
	const base = "OwnerPaused = False\nOwnerGpuProcs = 0\nOwnerLoad = 0.5\nHostMemAvailableMb = 5000\nHostUtcOffset = -21600\n"
	in.seen = seenByWatch(base+"OwnerIdleSeconds = undefined\nOwnerUnseenReason = the session of PC\\alice does not report its input\n", true)
	out, d, err := answer(in)
	want := "the owner's activity cannot be seen: the session of PC/alice does not report its input"
	if err != nil || d.mayStart || !d.mustLeave || !strings.Contains(out, "\nJobsBlockedBy = \"unseen\"\n") ||
		!strings.Contains(out, "\nJobsBlockedReason = \""+want+"\"\n") || !strings.Contains(out, "\nOwnerBack = True\n") ||
		strings.Contains(out, "OwnerUnseenReason") {
		t.Errorf("unseen: %q, %+v, %v", out, d, err)
	}
	in.seen = seenByWatch(base+"OwnerIdleSeconds = undefined\n", true)
	if _, d, _ := answer(in); !d.mustLeave || d.why != "the owner's activity cannot be seen" {
		t.Errorf("an older htc-wsl: %+v", d)
	}
	in.seen = seenByWatch(base+"OwnerIdleSeconds = 1000\nOwnerUnseenReason = the session of PC\\alice does not report its input\n", true)
	if _, d, _ := answer(in); !d.mayStart {
		t.Errorf("seen: %+v", d)
	}
}
