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

package report

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/release"
)

const why = "the central manager's name cm.example.org does not resolve (no answer in 5 s)"

// fakeLookup is a check of names that reads files and the configuration from
// maps, and looks names up with host.
func fakeLookup(files map[string]string, condorHost *string, host func(context.Context, string) ([]string, error)) lookup {
	return lookup{
		command: func(_ context.Context, name string, args ...string) (string, bool) {
			if condorHost == nil || name != "condor_config_val" || len(args) != 1 || args[0] != "CONDOR_HOST" {
				return "", false
			}
			return *condorHost + "\n", true
		},
		readFile: func(path string) ([]byte, error) {
			if text, ok := files[path]; ok {
				return []byte(text), nil
			}
			return nil, os.ErrNotExist
		},
		host:  host,
		fresh: func(text string, _ float64) bool { return strings.HasPrefix(text, "Time = 95\n") },
	}
}

func unanswered(_ context.Context, name string) ([]string, error) {
	return nil, &net.DNSError{Err: "i/o timeout", Name: name, IsTimeout: true}
}

func TestTheHostOfCondorHost(t *testing.T) {
	for value, want := range map[string]string{
		"cm.example.org": "cm.example.org", "cm.example.org:9618": "cm.example.org", "cm.example.org, cm2.example.org": "cm.example.org",
		"<cm.example.org:9618?sock=c>": "cm.example.org", "<cm.example.org?sock=c>": "cm.example.org", "192.0.2.9": "",
		"192.0.2.9:9618": "", "<192.0.2.9:9618?addrs=x>": "", "[2001:db8::1]:9618": "", "2001:db8::1": "", "": "", "  \n": "",
	} {
		if got := hostName(value); got != want {
			t.Errorf("%q: %q", value, got)
		}
	}
}

func TestALookup(t *testing.T) {
	for want, host := range map[string]func(context.Context, string) ([]string, error){
		"": func(context.Context, string) ([]string, error) { return []string{"192.0.2.9"}, nil },
		"no such host": func(_ context.Context, name string) ([]string, error) {
			return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
		},
		"no address": func(context.Context, string) ([]string, error) { return nil, nil },
		"broken":     func(context.Context, string) ([]string, error) { return nil, errors.New("broken") },
	} {
		if got := fakeLookup(nil, nil, host).resolve("cm.example.org", resolveWait); got != want {
			t.Errorf("%q: %q", want, got)
		}
	}
}

func TestALookupThatHangsIsGivenUp(t *testing.T) {
	hung := make(chan struct{})
	t.Cleanup(func() { close(hung) })
	host := func(context.Context, string) ([]string, error) { // nor does it heed its context
		<-hung
		return nil, nil
	}
	start := time.Now()
	if got := fakeLookup(nil, nil, host).resolve("cm.example.org", 200*time.Millisecond); got != "no answer in 0.2 s" {
		t.Errorf("%q", got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
}

func TestALongErrorIsShortened(t *testing.T) {
	long := "read udp 172.18.0.2:39871->127.0.0.11:53: read: connection refused, and then some more"
	host := func(_ context.Context, name string) ([]string, error) {
		return nil, &net.DNSError{Err: long, Name: name}
	}
	if got := fakeLookup(nil, nil, host).resolve("cm.example.org", resolveWait); got != long[:mostPart]+"..." {
		t.Errorf("%q", got)
	}
}

// fakeNetIP answers lookups of IPv4 addresses with a, and of IPv6 addresses
// with b, or not until ctx ends if they are nil.
func fakeNetIP(a, b []netip.Addr) func(context.Context, string, string) ([]netip.Addr, error) {
	return func(ctx context.Context, network, name string) ([]netip.Addr, error) {
		answer := map[string][]netip.Addr{"ip4": a, "ip6": b}[network]
		if answer == nil {
			<-ctx.Done()
			return nil, &net.DNSError{Err: "i/o timeout", Name: name, IsTimeout: true}
		}
		return answer, nil
	}
}

func TestEitherKindOfAddressIsEnough(t *testing.T) {
	v4, v6 := []netip.Addr{netip.MustParseAddr("192.0.2.9")}, []netip.Addr{netip.MustParseAddr("2001:db8::9")}
	for _, c := range []struct {
		a, b []netip.Addr
		want string
	}{{v4, nil, ""}, {nil, v6, ""}, {nil, nil, "no answer in 0.2 s"}} {
		start := time.Now()
		if got := fakeLookup(nil, nil, either(fakeNetIP(c.a, c.b))).resolve("cm.example.org", 200*time.Millisecond); got != c.want {
			t.Errorf("%v %v: %q", c.a, c.b, got)
		}
		if d := time.Since(start); c.want == "" && d > 100*time.Millisecond {
			t.Errorf("%v %v: took %v", c.a, c.b, d)
		}
	}
}

func TestWhatIsSaidOfTheNameServers(t *testing.T) {
	cm := "cm.example.org"
	files := map[string]string{
		resolvConf:  "nameserver 127.0.0.11\nsearch example.org\noptions ndots:0\n\n# ExtServers: [10.255.255.254]\n",
		htcep.Guard: "Time = 95\nBlockedNets = \"10.0.0.0/8\"\nGateways = \"192.168.1.1\"\nNameServers = \"192.0.2.53,192.0.2.54\"\n",
	}
	l := fakeLookup(files, &cm, unanswered)
	check := func(want string) {
		t.Helper()
		got, ok := l.names(time.Now().Add(limit))
		if !ok || got != want {
			t.Errorf("%q, %v", got, ok)
		}
	}
	check(why + "; this container asks 127.0.0.11, which sends to 10.255.255.254; the guard lets it reach 192.0.2.53, 192.0.2.54")
	// The guard names none of the machine's own, but Docker may still send
	// lookups elsewhere: nothing is said of the guard.
	files[htcep.Guard] = "Time = 95\nBlockedNets = \"10.0.0.0/8\"\nGateways = \"192.168.1.1\"\nNameServers = \"\"\n"
	files[resolvConf] = "nameserver 192.0.2.53\nnameserver 2001:db8::53\nnameserver bogus\n"
	check(why + "; this container asks 192.0.2.53, 2001:db8::53")
	files[htcep.Guard] = "Time = 95\nBlockedNets = \"10.0.0.0/8\"\nGateways = \"\"\nNameServers = \"\"\n"
	check(why + "; this container asks 192.0.2.53, 2001:db8::53; the guard finds no way out")
	// An old report of the guard's, or one that does not say, is not read.
	files[htcep.Guard] = "Time = 80\nBlockedNets = \"10.0.0.0/8\"\nGateways = \"192.168.1.1\"\nNameServers = \"192.0.2.53\"\n"
	delete(files, resolvConf)
	check(why + "; this container asks no name server")
	files[htcep.Guard] = "Time = 95\nBlockedNets = \"10.0.0.0/8\"\n"
	check(why + "; this container asks no name server")
}

func TestNothingIsSaidWhenTheNameResolves(t *testing.T) {
	cm := "cm.example.org:9618"
	resolved := func(context.Context, string) ([]string, error) { return []string{"192.0.2.9"}, nil }
	if got, ok := fakeLookup(nil, &cm, resolved).names(time.Now().Add(limit)); got != "" || !ok {
		t.Errorf("%q, %v", got, ok)
	}
	// An address, or none, is nothing to look up.
	called := func(context.Context, string) ([]string, error) { t.Error("looked up"); return nil, nil }
	for _, cm := range []string{"192.0.2.9:9618", ""} {
		if got, ok := fakeLookup(nil, &cm, called).names(time.Now().Add(limit)); got != "" || !ok {
			t.Errorf("%q: %q, %v", cm, got, ok)
		}
	}
}

func TestWhatCouldNotBeChecked(t *testing.T) {
	called := func(context.Context, string) ([]string, error) { t.Error("looked up"); return nil, nil }
	if got, ok := fakeLookup(nil, nil, called).names(time.Now().Add(limit)); got != "" || ok {
		t.Errorf("no CONDOR_HOST: %q, %v", got, ok)
	}
	cm := "cm.example.org"
	if got, ok := fakeLookup(nil, &cm, called).names(time.Now().Add(500 * time.Millisecond)); got != "" || ok {
		t.Errorf("too little time: %q, %v", got, ok)
	}
}

func TestTheLookupFitsInWhatIsLeftOfTheReport(t *testing.T) {
	cm := "cm.example.org"
	var given time.Duration
	host := func(ctx context.Context, _ string) ([]string, error) {
		d, _ := ctx.Deadline()
		given = time.Until(d)
		return []string{"192.0.2.9"}, nil
	}
	fakeLookup(nil, &cm, host).names(time.Now().Add(3 * time.Second))
	if given > 3*time.Second || given < 2*time.Second {
		t.Errorf("%v", given)
	}
	fakeLookup(nil, &cm, host).names(time.Now().Add(limit))
	if given > resolveWait {
		t.Errorf("%v", given)
	}
}

// missedIn starts a test's count of misses with text, or none if it is nil.
func missedIn(t *testing.T, text *string) {
	t.Helper()
	was := missedPath
	t.Cleanup(func() { missedPath = was })
	missedPath = filepath.Join(t.TempDir(), "names-missed")
	if text != nil {
		if err := os.WriteFile(missedPath, []byte(*text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func readMissed(t *testing.T) string {
	t.Helper()
	b, _ := os.ReadFile(missedPath) //nolint:gosec // a test's file
	return string(b)
}

func TestAProblemOnceItFailsTwiceInARow(t *testing.T) {
	missedIn(t, nil)
	for i, c := range []struct {
		why     string
		checked bool
		want    string
	}{
		{why, true, ""},
		{why, true, why},
		{why + "!", true, why + "!"},
		{"", true, ""},
		{why, true, ""}, // the count starts again
	} {
		if got := tally(c.why, c.checked); got != c.want {
			t.Errorf("%d: %q", i, got)
		}
	}
	if got := readMissed(t); got != "1\n"+why+"\n" {
		t.Errorf("%q", got)
	}
}

func TestACheckThatCouldNotBeMadeChangesNothing(t *testing.T) {
	// Not finding CONDOR_HOST, or not ending in time, is not a name that
	// resolves: the count stays, and so does the fault once there is one.
	for _, kept := range []string{"1\n" + why + "\n", "5\n" + why + "\n"} {
		missedIn(t, &kept)
		want := ""
		if strings.HasPrefix(kept, "5") {
			want = why
		}
		if got := tally("", false); got != want || readMissed(t) != kept {
			t.Errorf("%q: %q, %q", kept, got, readMissed(t))
		}
	}
}

func TestACountThatCannotBeRead(t *testing.T) {
	for _, kept := range []string{"", "two\n" + why, "-3\n" + why, "99999999999999999999\n" + why, "\x00\xff"} {
		missedIn(t, &kept)
		if got := tally("", false); got != "" {
			t.Errorf("%q: %q", kept, got)
		}
		if got := tally(why, true); got != "" || readMissed(t) != "1\n"+why+"\n" {
			t.Errorf("%q: %q, %q", kept, got, readMissed(t))
		}
	}
	// Nor if it is not a file at all.
	missedIn(t, nil)
	if err := os.Mkdir(missedPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := tally(why, true); got != "" {
		t.Errorf("%q", got)
	}
}

func TestItComesFirst(t *testing.T) {
	for i, c := range []struct {
		blocked, reason, wantBlocked, wantReason string
	}{
		{"owner, memory", "the owner is active", "fault", why},
		{"", "", "fault", why},
		{"draining", "updating", "fault", why},
		{"fault", "the startd does not answer", "fault", "the startd does not answer; " + why},
		{"fault, owner", "the firewall is not in place", "fault", "the firewall is not in place; " + why},
		{"vpn", "waiting for the VPN: it is not registered", "fault, vpn", "waiting for the VPN: it is not registered; " + why},
		{"selftest, fault", "x", "fault, selftest", "x; " + why},
		{"fault", strings.Repeat("y", 150), "fault", strings.Repeat("y", mostOther) + "...; " + why},
	} {
		got := values(withNames([]field{{"CpusBusy", int64(0)}, {"JobsBlockedBy", c.blocked}, {"JobsReason", c.reason}}, why))
		want := map[string]any{"CpusBusy": int64(0), "JobsBlockedBy": c.wantBlocked, "JobsReason": c.wantReason}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%d: %v", i, got)
		}
	}
}

func TestWhatResolvConfSaysIsQuoted(t *testing.T) {
	cm := "cm.example.org"
	files := map[string]string{resolvConf: "nameserver 192.0.2.53\"\n# ExtServers: [a\"b\\c\x01d]\n"}
	reason, _ := fakeLookup(files, &cm, unanswered).names(time.Now().Add(limit))
	printed := lines(withNames([]field{{"JobsBlockedBy", "owner"}, {"JobsReason", "the owner is active"}}, reason))
	for _, line := range printed {
		if value := line[strings.Index(line, `"`)+1 : len(line)-1]; strings.ContainsAny(value, "\"\\\x01\n") {
			t.Errorf("%q", line)
		}
	}
	got, err := release.ParseReport(strings.Join(printed, "\n") + "\n")
	if err != nil || !reflect.DeepEqual(got.JobsBlockedBy, []string{"fault"}) ||
		got.JobsReason != why+"; this container asks no name server, which sends to a'b/c d" {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestTheReasonIsShort(t *testing.T) {
	cm := "cm.example.org"
	files := map[string]string{
		resolvConf:  "nameserver 127.0.0.11\n# ExtServers: [host(192.168.65.7)]\n",
		htcep.Guard: "Time = 95\nBlockedNets = \"10.0.0.0/8\"\nGateways = \"192.168.1.1\"\nNameServers = \"192.168.65.7\"\n",
	}
	reason, _ := fakeLookup(files, &cm, unanswered).names(time.Now().Add(limit))
	if len(reason) > 200 {
		t.Errorf("%d bytes: %q", len(reason), reason)
	}
}

func TestTheOtherReasonSurvivesTheLongestReason(t *testing.T) {
	cm := strings.Repeat("c", 80) + ".example.org"
	files := map[string]string{
		resolvConf: "nameserver fe80::1111:2222:3333:4444%eth0\nnameserver fe80::5555:6666:7777:8888%eth0\n" +
			"nameserver fe80::9999:aaaa:bbbb:cccc%eth0\nnameserver 192.0.2.1\n# ExtServers: [" + strings.Repeat("x", 90) + "]\n",
		htcep.Guard: "Time = 95\nBlockedNets = \"\"\nGateways = \"192.168.1.1\"\nNameServers = \"192.168.100.101,192.168.100.102,192.168.100.103,192.168.100.104\"\n",
	}
	long := func(_ context.Context, name string) ([]string, error) {
		return nil, &net.DNSError{Err: strings.Repeat("e", 200), Name: name}
	}
	reason, _ := fakeLookup(files, &cm, long).names(time.Now().Add(limit))
	other := "the startd does not answer"
	printed := lines(withNames([]field{{"JobsBlockedBy", "fault"}, {"JobsReason", other}}, reason))
	got, err := release.ParseReport(strings.Join(printed, "\n") + "\n")
	if err != nil || !strings.HasPrefix(got.JobsReason, other+"; the central manager's name ccc") {
		t.Errorf("%+v, %v", got, err)
	}
}

// slowCommand is condor_config_val that answers only at its context's end,
// and condor_status that the startd does not answer.
func slowCommand(ctx context.Context, name string, args ...string) (string, bool) {
	if name == "condor_config_val" && len(args) == 1 && args[0] == "CONDOR_HOST" {
		<-ctx.Done()
	}
	return "", false
}

func TestTheReportInTimeWhenTheLookupHangs(t *testing.T) {
	kept := "5\n" + why + "\n"
	fake(t, startdAnswers{}, ptr(ready), "")
	missedIn(t, &kept)
	movedPath = filepath.Join(t.TempDir(), "bytes-moved.json")
	hung := make(chan struct{})
	t.Cleanup(func() { close(hung) })
	lookupHost = func(context.Context, string) ([]string, error) {
		<-hung
		return nil, nil
	}
	start := time.Now()
	got := values(report(start.Add(shortest + 100*time.Millisecond)))
	if d := time.Since(start); d > shortest+time.Second {
		t.Errorf("took %v", d)
	}
	if got["JobsBlockedBy"] != "fault" || !strings.HasPrefix(got["JobsReason"].(string),
		"the startd does not answer; the central manager's name cm.example.org does not resolve (no answer in ") {
		t.Errorf("%v", got)
	}
	// So does a slow condor_config_val, and the fault stays.
	command = slowCommand
	start = time.Now()
	kept = readMissed(t)
	got = values(report(start.Add(300 * time.Millisecond)))
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
	if got["JobsBlockedBy"] != "fault" || readMissed(t) != kept {
		t.Errorf("%v, %q", got, readMissed(t))
	}
	missedIn(t, ptr("1\n"+why+"\n"))
	if got = values(report(time.Now().Add(300 * time.Millisecond))); got["JobsBlockedBy"] == "fault" && got["JobsReason"] != "the startd does not answer" {
		t.Errorf("one miss: %v", got)
	}
}
