package vpncheck

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

func TestFollowsTheBrokersLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CcbLog")
	e := &farEnd{log: follow(path)}
	defer e.log.close()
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

func TestALogThatIsRotated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "CcbLog")
	appendTo(t, path, "one\ntw")
	f := follow(path)
	defer f.close()
	if got := f.lines(); len(got) != 1 || string(got[0]) != "one" {
		t.Errorf("%q", got)
	}
	appendTo(t, path, "o\n")
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	appendTo(t, path+".old", "three\n")
	appendTo(t, path, "four\nfi")
	var got []string
	for _, l := range f.lines() {
		got = append(got, string(l))
	}
	if !slices.Equal(got, []string{"two", "three", "four"}) {
		t.Errorf("%q", got)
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
	dir := sharedPort(t)
	told := false
	pool := newPoolCCB(filepath.Join(dir, "SharedPortLog"), func() float64 { return 0 })
	pool.reload = func() { told = true }
	defer pool.log.close()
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
	dir := sharedPort(t)
	if err := os.WriteFile(sharedPortAd, []byte(fmt.Sprintf(ad, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	appendTo(t, filepath.Join(dir, "SharedPortLog"), "12/19/26 19:45:15 CCBListener: registered with CCB server cm as ccbid 192.0.2.1:9618#1\n")
	now := 0.0
	pool := newPoolCCB(filepath.Join(dir, "SharedPortLog"), func() float64 { return now })
	defer pool.log.close()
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
		`{"Implements": ["IpamDriver"]}`: false, `{"Implements": "NetworkDriverX"}`: true, `{}`: false, `[]`: false,
		`{"Implements": ["NetworkDriver"]} x`: false, `nonsense`: false, `{"Implements": {"NetworkDriver": 1}}`: true,
		`{"Implements": null}`: false, `{"Implements": [1, "NetworkDriver"]}`: true,
	} {
		if got := implementsDriver([]byte(body)); got != want {
			t.Errorf("%s: %v", body, got)
		}
	}
}

func TestUnquote(t *testing.T) {
	for in, want := range map[string]string{
		"abc": "abc", "a%20b": "a b", "%3f%3D%26": "?=&", "%": "%", "%4": "%4", "%%41": "%A", "%zz": "%zz",
		"%e2%82%ac": "\u20ac", "%e2%82": "\ufffd", "%ffé%41": "\ufffdéA", "%e2é%82%ac": "\ufffdé\ufffd\ufffd",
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
	for f, want := range map[float64]string{0: "0.0", 12345.67: "12345.67", 12345.6: "12345.6", 100: "100.0", 1e16: "1e+16"} {
		if got := formatFloat(f); got != want {
			t.Errorf("%v: %q", f, got)
		}
	}
}
