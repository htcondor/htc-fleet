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

package ep

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// fake puts programs that are shell scripts first on the PATH.
func fake(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, text := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+text+"\n"), 0o700); err != nil { //nolint:gosec // a test's program
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func testEP(t *testing.T) *ep {
	t.Helper()
	e := defaults()
	dir := t.TempDir()
	e.run, e.proc1, e.cache = dir+"/run", dir+"/container.log", dir+"/status"
	if err := os.Mkdir(e.run, 0o700); err != nil {
		t.Fatal(err)
	}
	return e
}

func told(t *testing.T, e *ep) string {
	t.Helper()
	text, err := os.ReadFile(e.proc1)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func TestDrain(t *testing.T) {
	address := t.TempDir() + "/.startd_address"
	if err := os.WriteFile(address, []byte("<10.0.0.2:9618?sock=startd>\n$CondorVersion$\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, file, drain, want string
	}{
		{"no address", "/nonexistent", "exit 0", "ep: the startd's address is not known, so HTCondor was not asked to drain\n"},
		{"drains", address, `[ "$4" = "<10.0.0.2:9618?sock=startd>" ] && [ "$3" = "the execution point is being replaced" ]`, "ep: HTCondor drains the machine\n"},
		{"again", address, "echo 'Draining already in progress' >&2; exit 1", ""},
		{"fails", address, "echo 'no such startd'; echo; exit 1", "ep: condor_drain: no such startd\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fake(t, map[string]string{"condor_config_val": "echo STARTD_ADDRESS_FILE = " + c.file, "condor_drain": c.drain})
			e := testEP(t)
			if code := e.drain(); code != 0 {
				t.Errorf("exit %d", code)
			}
			if got := told(t, e); got != c.want {
				t.Errorf("told %q", got)
			}
			if _, err := os.Stat(e.run + "/draining"); err != nil {
				t.Error(err)
			}
		})
	}
	e := testEP(t)
	e.run += "/missing"
	if code := e.drain(); code != 1 {
		t.Errorf("without its folder: exit %d", code)
	}
}

func TestIdle(t *testing.T) {
	e := testEP(t)
	if e.idle() != 1 {
		t.Error("idle without draining")
	}
	if err := touch(e.run + "/draining"); err != nil {
		t.Fatal(err)
	}
	if e.idle() != 1 {
		t.Error("idle as the drain began")
	}
	then := time.Now().Add(-15 * time.Second)
	if err := os.Chtimes(e.run+"/draining", then, then); err != nil {
		t.Fatal(err)
	}
	if want := map[bool]int{true: 1, false: 0}[running("condor_starter")]; e.idle() != want {
		t.Errorf("idle 15 s after the drain: %d", e.idle())
	}
}

func TestUsage(t *testing.T) {
	if code := Main([]string{"stop"}); code != 2 {
		t.Errorf("exit %d", code)
	}
}

func TestNames(t *testing.T) {
	for host, want := range map[string]string{
		"spark-1a.example.org\n": "spark-1a",
		"":                       "spark",
		"\xffbad_name!\n":        "badname",
		".x":                     "spark",
	} {
		got := nameConf([]byte(host), "0b6a\n")
		if exp := "NETWORK_HOSTNAME = " + want + "-scavenge\nPRIVATE_NETWORK_NAME = spark-0b6a\n"; got != exp {
			t.Errorf("%q: %q", host, got)
		}
	}
}

func TestWaitsGrow(t *testing.T) {
	wait, got := 20, []int{20}
	for range 5 {
		wait = nextWait(wait)
		got = append(got, wait)
	}
	for i, want := range []int{20, 40, 80, 160, 300, 300} {
		if got[i] != want {
			t.Fatalf("%v", got)
		}
	}
}

func TestAwaitCache(t *testing.T) {
	e := testEP(t)
	c := &container{ep: e, begun: time.Now(), stop: make(chan struct{})}
	for _, size := range []string{"", "0", "x"} {
		fake(t, map[string]string{"condor_config_val": "echo HTC_EP_PELICAN_CACHE_SIZE = " + size})
		began := time.Now()
		c.awaitCache()
		if time.Since(began) > 2*time.Second {
			t.Errorf("waited for a cache of %q", size)
		}
	}
	fake(t, map[string]string{"condor_config_val": "echo HTC_EP_PELICAN_CACHE_SIZE = 1000"})
	if err := os.WriteFile(e.cache, []byte("Time = 1\nSizeMb = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(1500 * time.Millisecond)
		_ = os.WriteFile(e.cache, []byte("Time = 1\nSizeMb = 1000\n"), 0o600)
	}()
	began := time.Now()
	c.awaitCache()
	if took := time.Since(began); took < time.Second || took > 4*time.Second {
		t.Errorf("waited %v for the cache", took)
	}
	c.stopping.Store(true)
	if err := os.WriteFile(e.cache, []byte("SizeMb = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	began = time.Now()
	c.awaitCache()
	if time.Since(began) > 2*time.Second {
		t.Error("waited while stopping")
	}
}

func TestAKnobThatIsNotSetIsNotAFailure(t *testing.T) {
	e := testEP(t)
	fake(t, map[string]string{"condor_config_val": "echo '# Configuration from machine: x'; echo 'CCB_VPN_SOCKET = /run/x.sock'"})
	if v, ok := e.configValue("CCB_VPN_SOCKET"); !ok || v != "/run/x.sock" {
		t.Errorf("%q, %v", v, ok)
	}
	if v, ok := e.configValue("CCB_OUTBOUND_NEXT_HOP"); !ok || v != "" {
		t.Errorf("not set: %q, %v", v, ok)
	}
	fake(t, map[string]string{"condor_config_val": "echo 'CCB_VPN_SOCKET = /run/x.sock'; exit 1"})
	if _, ok := e.configValue("CCB_VPN_SOCKET"); ok {
		t.Error("read a configuration that cannot be read")
	}
}

func TestTheVPNIsNotSkippedWhileTheConfigurationCannotBeRead(t *testing.T) {
	e := testEP(t)
	c := &container{ep: e, begun: time.Now(), stop: make(chan struct{})}
	flag := t.TempDir() + "/readable"
	fake(t, map[string]string{"condor_config_val": "[ -e " + flag + " ] || exit 1; echo 'CCB_VPN_SOCKET = /run/x.sock'"})
	go func() {
		time.Sleep(time.Second)
		_ = os.WriteFile(flag, nil, 0o600)
	}()
	began := time.Now()
	if got := c.vpnSocket(); got != "/run/x.sock" {
		t.Errorf("socket %q", got)
	}
	if took := time.Since(began); took < time.Second {
		t.Errorf("gave up after %v", took)
	}
}

func TestAReloadThatCannotReadTheConfigurationFails(t *testing.T) {
	e := testEP(t)
	fake(t, map[string]string{"condor_config_val": "exit 1"})
	if code := e.reload(); code != 1 {
		t.Errorf("exit %d", code)
	}
}

func TestAMasterStoppedBeforeTheStartdEndsWithItsStatus(t *testing.T) {
	for _, stopping := range []bool{true, false} {
		c := &container{ep: testEP(t), begun: time.Now(), stop: make(chan struct{}), finished: make(chan struct{}), code: 143}
		close(c.finished)
		c.stopping.Store(stopping)
		want := map[bool]int{true: 143, false: 1}[stopping]
		if code := c.finish(0); code != want {
			t.Errorf("stopping %v: exit %d, want %d", stopping, code, want)
		}
	}
}

// HTCondor's configuration cannot be read before every file it includes from
// the container's own directory exists, so ep makes them before it keeps the
// limits that evict reads from it.
func TestWhatTheConfigurationIncludesIsMadeBeforeTheLimits(t *testing.T) {
	e := testEP(t)
	text, err := os.ReadFile("../release/ep.machine.conf")
	if err != nil {
		t.Fatal(err)
	}
	conf := string(text)
	var included []string
	for _, m := range regexp.MustCompile(`(?m)^include : `+regexp.QuoteMeta(htcep.Local)+`/(\S+)$`).
		FindAllStringSubmatch(conf, -1) {
		included = append(included, m[1])
	}
	if len(included) < 2 {
		t.Fatalf("ep.machine.conf includes %v", included)
	}
	was := saveLimits
	defer func() { saveLimits = was }()
	saved := false
	saveLimits = func() error {
		saved = true
		for _, name := range included {
			if _, err := os.Stat(filepath.Join(e.run, name)); err != nil { //nolint:gosec // the test's own directory
				t.Errorf("the limits were read before %s was made", name)
			}
		}
		return nil
	}
	if !e.configure([]byte("pc.example.org"), "u") || !saved {
		t.Error("the limits were not kept")
	}
}
