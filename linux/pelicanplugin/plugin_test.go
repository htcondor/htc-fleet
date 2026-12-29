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

package pelicanplugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain runs the test binary as a fake of HTCondor's plugin when it is
// called "plugin", and as this program when HTC_EP_TEST_WRAPPER says where
// the plugin and the door are.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "plugin" {
		os.Exit(fake(os.Args[1:]))
	}
	if w := os.Getenv("HTC_EP_TEST_WRAPPER"); w != "" {
		plugin, cacheSocket, _ = strings.Cut(w, " ")
		os.Exit(Main(os.Args[1:]))
	}
	os.Exit(m.Run())
}

var fakeURL = regexp.MustCompile(`Url = "([^"]*)"`)

// fake fails for the URLs in FAIL_WITH_CACHE if it was told of the cache,
// and for those in FAIL always.
func fake(args []string) int {
	cached, told := os.LookupEnv("PELICAN_CLIENT_PREFERREDCACHES")
	var c any
	if told {
		c = cached
	}
	line, _ := json.Marshal([]any{args, c})
	f, err := os.OpenFile(os.Getenv("CALLS"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // the file that the test names
	if err != nil {
		return 3
	}
	_, _ = fmt.Fprintf(f, "%s\n", line)
	_ = f.Close()
	if !slices.Contains(args, "-infile") {
		return 0
	}
	fail := strings.Fields(os.Getenv("FAIL"))
	if cached != "" {
		fail = append(fail, strings.Fields(os.Getenv("FAIL_WITH_CACHE"))...)
	}
	in, _ := os.ReadFile(args[1]) //nolint:gosec // the file that the test names
	out, code := "", 0
	for _, m := range fakeURL.FindAllStringSubmatch(string(in), -1) {
		bad := slices.Contains(fail, m[1])
		if bad {
			code = 1
		}
		out += fmt.Sprintf("[ TransferUrl = \"%s\"; TransferSuccess = %t; Cached = %t ]\n", m[1], !bad, cached != "")
	}
	if err := os.WriteFile(args[3], []byte(out), 0o600); err != nil { //nolint:gosec // the file that the wrapper names
		return 3
	}
	return code
}

type call struct {
	args   []string
	cached *string
}

type setup struct {
	t        *testing.T
	tmp      string
	listener net.Listener
	refuse   atomic.Bool
	// digests are the Digest headers that the door gives to HEAD, by path.
	digests sync.Map
}

func newSetup(t *testing.T) *setup {
	// Short, because a socket's path is at most some 100 characters long.
	tmp, err := os.MkdirTemp("/tmp", "plugin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(tmp, "plugin")); err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "unix", filepath.Join(tmp, "door"))
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = l.Close() })
	s := &setup{t: t, tmp: tmp, listener: l}
	go s.door()
	return s
}

// door answers each request, unless refuse is set: then it closes each
// connection at once. A HEAD of a path in digests gets its Digest header.
func (s *setup) door() {
	for {
		c, err := s.listener.Accept()
		if err != nil {
			return
		}
		if !s.refuse.Load() {
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			answer := "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"
			if r, err := http.ReadRequest(bufio.NewReader(c)); err == nil && r.Method == http.MethodHead {
				if d, ok := s.digests.Load(r.URL.Path); ok && d != "" {
					answer = "HTTP/1.1 200 OK\r\nDigest: " + d.(string) + "\r\nContent-Length: 1000\r\n\r\n"
				}
			}
			_, _ = io.WriteString(c, answer)
		}
		_ = c.Close()
	}
}

// run runs the program in a process of its own: its exit code, the results,
// and each call of the plugin.
func (s *setup) run(urls []string, more []string, environ ...string) (int, string, []call) {
	t := s.t
	var in strings.Builder
	for n, u := range urls {
		fmt.Fprintf(&in, `[ LocalFileName = "/x/[%d"; Url = "%s" ]`, n, u)
	}
	if err := os.WriteFile(filepath.Join(s.tmp, "in"), []byte(in.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"out", "calls"} {
		_ = os.Remove(filepath.Join(s.tmp, name))
	}
	args := slices.Clone(more)
	if len(urls) > 0 {
		args = append([]string{"-infile", filepath.Join(s.tmp, "in"), "-outfile", filepath.Join(s.tmp, "out")}, more...)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(context.Background(), self, args...) //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), "HTC_EP_TEST_WRAPPER="+filepath.Join(s.tmp, "plugin")+" "+filepath.Join(s.tmp, "door"),
		"CALLS="+filepath.Join(s.tmp, "calls"))
	cmd.Env = append(cmd.Env, environ...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	code := 0
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	f, err := os.Open(filepath.Join(s.tmp, "calls"))
	if errors.Is(err, os.ErrNotExist) {
		out, _ := os.ReadFile(filepath.Join(s.tmp, "out"))
		return code, string(out), nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var calls []call
	for sc := bufio.NewScanner(f); sc.Scan(); {
		var raw []json.RawMessage
		var c call
		if err := json.Unmarshal(sc.Bytes(), &raw); err != nil || len(raw) != 2 {
			t.Fatalf("a call: %s", sc.Text())
		}
		_ = json.Unmarshal(raw[0], &c.args)
		_ = json.Unmarshal(raw[1], &c.cached)
		calls = append(calls, c)
	}
	entries, _ := os.ReadDir(s.tmp)
	for _, e := range entries {
		if !slices.Contains([]string{"plugin", "door", "in", "out", "calls", "job.ad"}, e.Name()) {
			t.Errorf("left behind: %s", e.Name())
		}
	}
	out, _ := os.ReadFile(filepath.Join(s.tmp, "out"))
	return code, string(out), calls
}

func cachedOf(calls []call) []string {
	var out []string
	for _, c := range calls {
		if c.cached == nil {
			out = append(out, "unset")
		} else {
			out = append(out, *c.cached)
		}
	}
	return out
}

func TestTheCacheComesBeforeTheFederations(t *testing.T) {
	s := newSetup(t)
	for _, u := range []string{"osdf:///a/b", "OSDF://a/b", "stash:///a", "pelican://osg-htc.org/a/b", "osdf:///a/model?recursive"} {
		code, _, calls := s.run([]string{u}, nil)
		want := []string{"unix://" + s.tmp + "/door,+"}
		if code != 0 || !slices.Equal(cachedOf(calls), want) {
			t.Errorf("%s: %d, %v", u, code, cachedOf(calls))
		}
	}
}

func TestWhenThePluginRunsAsItWould(t *testing.T) {
	s := newSetup(t)
	for _, c := range []struct {
		urls, more, environ []string
	}{
		{[]string{"pelican://itb.osg-htc.org/a"}, nil, nil},
		{[]string{"osdf:///a", "pelican://x.org/a"}, nil, nil},
		{[]string{"pelican://osg-htc.org.x.org/a"}, nil, nil},
		{[]string{"pelican://osg-htc.org@x.org/a"}, nil, nil},
		{[]string{"osdf:///a"}, []string{"-upload"}, nil},
		{nil, []string{"-classad"}, nil},
		{[]string{"osdf:///a"}, nil, []string{"PELICAN_NEAREST_CACHE=https://x"}},
		{[]string{"osdf:///a"}, nil, []string{"PELICAN_FEDERATION_DISCOVERYURL=x"}},
	} {
		code, _, calls := s.run(c.urls, c.more, c.environ...)
		if code != 0 || len(calls) != 1 || calls[0].cached != nil {
			t.Errorf("%v %v %v: %d, %v", c.urls, c.more, c.environ, code, cachedOf(calls))
		}
	}
	_, _, calls := s.run([]string{"osdf:///a"}, nil, "PELICAN_CLIENT_PREFERREDCACHES=https://mine")
	if got := cachedOf(calls); !slices.Equal(got, []string{"https://mine"}) {
		t.Errorf("a job's own cache: %v", got)
	}
	s.refuse.Store(true)
	_, _, calls = s.run([]string{"osdf:///a"}, nil)
	if len(calls) != 1 || calls[0].cached != nil {
		t.Errorf("the door has no place: %v", cachedOf(calls))
	}
	_ = s.listener.Close()
	_, _, calls = s.run([]string{"osdf:///a"}, nil)
	if len(calls) != 1 || calls[0].cached != nil {
		t.Errorf("without the door: %v", cachedOf(calls))
	}
}

func TestWhatFailsIsDownloadedAgainWithoutTheCache(t *testing.T) {
	s := newSetup(t)
	code, out, calls := s.run([]string{"osdf:///a", "osdf:///b"}, nil, "FAIL_WITH_CACHE=osdf:///b")
	if code != 0 || len(calls) != 2 || calls[1].cached != nil {
		t.Fatalf("%d, %v", code, cachedOf(calls))
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		first, _, _ := strings.Cut(line, "; ")
		last := line[strings.LastIndex(line, "; ")+2:]
		got = append(got, first+" "+last)
	}
	want := []string{`[ TransferUrl = "osdf:///a" Cached = true ]`, `[ TransferUrl = "osdf:///b" Cached = false ]`}
	if !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}

func TestWhatFailsInAnyCaseIsReported(t *testing.T) {
	s := newSetup(t)
	code, out, calls := s.run([]string{"osdf:///a", "osdf:///b"}, nil, "FAIL=osdf:///b")
	if code != 1 || len(calls) != 2 {
		t.Fatalf("%d, %d calls", code, len(calls))
	}
	for _, want := range []string{`[ TransferUrl = "osdf:///a"; TransferSuccess = true`, `[ TransferUrl = "osdf:///b"; TransferSuccess = false; Cached = false ]`} {
		if !strings.Contains(out, want) {
			t.Errorf("%q not in %q", want, out)
		}
	}
}

func TestTheSameURLTwice(t *testing.T) {
	s := newSetup(t)
	code, out, calls := s.run([]string{"osdf:///a", "osdf:///a"}, nil, "FAIL_WITH_CACHE=osdf:///a")
	if code != 0 || len(calls) != 2 || strings.Count(out, "Cached = false") != 2 {
		t.Errorf("%d, %d calls, %q", code, len(calls), out)
	}
}

func TestTheAdsInAText(t *testing.T) {
	for _, c := range []struct {
		text string
		want []string
	}{
		{`[a = "]["; b = [c = 1]][d = "\"]"]` + "\n [ ]", []string{`[a = "]["; b = [c = 1]]`, `[d = "\"]"]`, "[ ]"}},
		{"] [a = 1]", nil},
		{"", nil},
	} {
		if got := ads(c.text); !slices.Equal(got, c.want) {
			t.Errorf("ads(%q) = %q", c.text, got)
		}
	}
}

func TestAURLThatIsNotTheFiles(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	for _, ad := range []string{`[ Url = "osdf:///a"; PluginData = [ Url = "x" ] ]`, `[ LocalFileName = "x" ]`, `[ Url = "osdf:///a\"b" ]`} {
		if err := os.WriteFile(in, []byte(ad), 0o600); err != nil {
			t.Fatal(err)
		}
		if wanted([]string{"-infile", in, "-outfile", "x"}, nil, func() bool { return true }) {
			t.Errorf("wanted for %s", ad)
		}
	}
}

func TestTheURLsTheCacheMayHave(t *testing.T) {
	for _, c := range []struct {
		url, federation string
		want            bool
	}{
		{"osdf:///a/b", "osg-htc.org", true},
		{"OSDF://ospool/a", "osg-htc.org", true},
		{"stash:///a?recursive", "osg-htc.org", true},
		{"pelican://osg-htc.org/a", "osg-htc.org", true},
		{"pelican://OSG-HTC.org:443/a", "osg-htc.org", true},
		{"pelican://fed.example/a", "fed.example", true},
		{"osdf:///a", "fed.example", false},
		{"stash:///a", "fed.example", false},
		{"pelican://osg-htc.org/a", "fed.example", false},
		{"pelican://osg-htc.org:8443/a", "osg-htc.org", false},
		{"pelican://osg-htc.org.x.org/a", "osg-htc.org", false},
		{"pelican://osg-htc.org@x.org/a", "osg-htc.org", false},
		{"pelican://u@osg-htc.org/a", "osg-htc.org", false},
		{"osdf://u@ospool/a", "osg-htc.org", false},
		{"osdf://ospool:1/a", "osg-htc.org", false},
		{"pelican://osg-htc.org/", "osg-htc.org", false},
		{"osdf:///", "osg-htc.org", false},
		{"pelican:///a", "osg-htc.org", false},
		{"token+osdf:///a", "osg-htc.org", false},
		{"https://osg-htc.org/a", "osg-htc.org", false},
		{"osdf:a", "osg-htc.org", false},
		{"osdf:///a b", "osg-htc.org", false},
		{"osdf:///a\u00a0b", "osg-htc.org", false},
		{"osdf:///a\u200bb", "osg-htc.org", false},
		{`osdf:///a\"b`, "osg-htc.org", false},
		{"osdf:///a\xffb", "osg-htc.org", false},
		{"", "osg-htc.org", false},
		{"pelican:///a", "", false},
		{"osdf:///a", "", false},
	} {
		if got := cached(c.url, c.federation); got != c.want {
			t.Errorf("cached(%q, %q) = %t", c.url, c.federation, got)
		}
	}
}

// jobAd writes a job's ad, and is the variable that names it.
func (s *setup) jobAd(lines ...string) string {
	path := filepath.Join(s.tmp, "job.ad")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		s.t.Fatal(err)
	}
	return "_CONDOR_JOB_AD=" + path
}

func TestASIFImageThatTheCacheCanNameIsNotDownloaded(t *testing.T) {
	s := newSetup(t)
	s.digests.Store("/ospool/x.sif", "crc32c=0a0b0c0d,md5=1B2M2Y8AsgTpgAmY7PhCfg==")
	image := "osdf:///ospool/x.sif"
	ad := s.jobAd("JobUniverse = 5", `ContainerImage = "x.sif"`, `ContainerImageFullPath = "`+image+`"`, `ContainerImageSource = "osdf"`, "WantSIF = true")
	code, out, calls := s.run([]string{image}, nil, ad)
	if code != 0 || len(calls) != 0 || !strings.Contains(out, `TransferUrl = "`+image+`"; TransferSuccess = true;`) ||
		!strings.Contains(out, "NotDownloaded = true") {
		t.Errorf("alone: %d, %d calls, %q", code, len(calls), out)
	}
	code, out, calls = s.run([]string{image, "osdf:///a", image}, nil, ad, "FAIL_WITH_CACHE=osdf:///a")
	if code != 0 || len(calls) != 2 || !strings.HasSuffix(calls[0].args[1], "in.image") {
		t.Fatalf("with another: %d, %v", code, calls)
	}
	if strings.Count(out, "NotDownloaded") != 2 || strings.Count(out, `TransferUrl = "osdf:///a"; TransferSuccess = true; Cached = false`) != 1 ||
		strings.Contains(out, "Cached = true") {
		t.Errorf("with another: %q", out)
	}
}

func TestASIFImageIsDownloadedOtherwise(t *testing.T) {
	s := newSetup(t)
	s.digests.Store("/ospool/x.sif", "crc32c=0a0b0c0d,md5=1B2M2Y8AsgTpgAmY7PhCfg==")
	s.digests.Store("/ospool/none.sif", "")
	s.digests.Store("/ospool/crc.sif", "crc32c=0a0b0c0d")
	s.digests.Store("/ospool/sha.sif", "sha=AAAA")
	for _, c := range []struct {
		image string
		ad    []string
	}{
		{"osdf:///ospool/none.sif", nil},
		{"osdf:///ospool/crc.sif", nil},
		{"osdf:///ospool/sha.sif", nil},
		{"osdf:///ospool/gone.sif", nil},
		{"osdf:///ospool/x.sif", []string{`ContainerImage = "osdf:///ospool/x.sif"`}},
		{"osdf:///ospool/x.sif", []string{`ContainerImage = "osdf:///ospool/x.sif"`, "WantSIF = false"}},
		{"osdf:///ospool/x.sif", []string{`ContainerImage = "osdf:///ospool/y.sif"`, "WantSIF = true"}},
		{"osdf:///ospool/x.sif", []string{`ContainerImage = "osdf:///ospool/x.sif"`, `ContainerImage = "osdf:///ospool/x.sif"`, "WantSIF = true"}},
		{"osdf:///ospool/x.sif?recursive", []string{`ContainerImage = "osdf:///ospool/x.sif?recursive"`, "WantSIF = true"}},
		{"osdf:///ospool/x.sif", []string{`ContainerImage = "x.sif"`, "WantSIF = true"}},
		{"osdf:///ospool/x.sif", []string{`ContainerImage = "x.sif"`, `ContainerImageFullPath = "osdf:///ospool/y.sif"`, "WantSIF = true"}},
	} {
		ad := c.ad
		if ad == nil {
			ad = []string{`ContainerImage = "` + c.image + `"`, "WantSIF = true"}
		}
		code, out, calls := s.run([]string{c.image}, nil, s.jobAd(ad...))
		if code != 0 || len(calls) != 1 || strings.Contains(out, "NotDownloaded") {
			t.Errorf("%s %q: %d, %d calls, %q", c.image, ad, code, len(calls), out)
		}
	}
	code, out, calls := s.run([]string{"osdf:///ospool/x.sif"}, nil)
	if code != 0 || len(calls) != 1 || strings.Contains(out, "NotDownloaded") {
		t.Errorf("without a job ad: %d, %d calls", code, len(calls))
	}
}
