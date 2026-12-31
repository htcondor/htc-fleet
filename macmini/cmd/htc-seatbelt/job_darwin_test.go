package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// slotSettings are settings for accounts named slotN.
func slotSettings(t *testing.T, execute string) *settings {
	t.Helper()
	s, err := parseText(t, strings.Replace(required, "/private/var/condor/execute", execute, 1))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRefusals(t *testing.T) {
	s := slotSettings(t, "/e")
	ok := account{uid: 601, name: "slot1", condorUID: 300, nobodyUID: -2}
	if err := refuse(s, ok, []uint32{0}); err != nil {
		t.Fatal("a slot's account was refused:", err)
	}
	for what, c := range map[string]struct {
		a      account
		owners []uint32
		want   string
	}{
		"root":              {account{uid: 0, name: "slot0", condorUID: 300, nobodyUID: -2}, nil, "root"},
		"condor by uid":     {account{uid: 300, name: "slot3", condorUID: 300, nobodyUID: -2}, nil, "HTCondor's own account"},
		"condor by name":    {account{uid: 301, name: "condor", condorUID: -1, nobodyUID: -2}, nil, "HTCondor's own account"},
		"nobody by uid":     {account{uid: -2, name: "slot9", condorUID: 300, nobodyUID: -2}, nil, "nobody"},
		"nobody by name":    {account{uid: 602, name: "nobody", condorUID: 300, nobodyUID: -2}, nil, "nobody"},
		"not dedicated":     {account{uid: 502, name: "alice", condorUID: 300, nobodyUID: -2}, nil, "does not match DEDICATED_EXECUTE_ACCOUNT_REGEXP"},
		"only part matches": {account{uid: 502, name: "slot1x", condorUID: 300, nobodyUID: -2}, nil, "does not match"},
		"a prefix matches":  {account{uid: 502, name: "xslot1", condorUID: 300, nobodyUID: -2}, nil, "does not match"},
		"owns the settings": {ok, []uint32{0, 601}, "owns htc-seatbelt or its settings"},
	} {
		if what == "owns the settings" && benchBuild {
			continue
		}
		err := refuse(s, c.a, c.owners)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %s", what, err, c.want)
		}
	}
	none := *s
	none.Dedicated = nil
	if err := refuse(&none, ok, nil); err == nil {
		t.Error("without DEDICATED_EXECUTE_ACCOUNT_REGEXP a job ran")
	}
}

// jobBench is an execute directory with one job's directory, of this account.
func jobBench(t *testing.T) (execute, dir string) {
	t.Helper()
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	execute = filepath.Join(top, "execute")
	dir = filepath.Join(execute, "dir_7", "scratch")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return execute, dir
}

func TestPrepare(t *testing.T) {
	execute, dir := jobBench(t)
	s := slotSettings(t, execute)
	s.Semaphores, s.Network, s.MemoryMB, s.Software = true, networkFull, 100, []string{"/opt/sw"}
	a := account{uid: os.Getuid(), name: "slot1", condorUID: -1, nobodyUID: -2}
	env := []string{"_CONDOR_SCRATCH_DIR=" + dir, "HOME=/Users/x", "FOO=bar", "PATH=/opt/bin"}
	p, err := prepare(s, a, env, []string{"/bin/echo", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if !p.dedicated || p.dir != dir || !p.box.Semaphores || !p.box.Network || p.box.Proxy != 0 || p.box.GPU || p.box.Dir != dir {
		t.Errorf("sandbox: %+v", p.box)
	}
	if !slices.Equal(p.command, []string{"/usr/sbin/taskpolicy", "-m", "100", "/bin/echo", "hi"}) {
		t.Errorf("command: %v", p.command)
	}
	if lookup(p.env, "HOME") != dir || lookup(p.env, "TMPDIR") != filepath.Join(dir, ".tmp") || lookup(p.env, "FOO") != "bar" ||
		lookup(p.env, "PATH") != "/opt/bin" || lookup(p.env, "USER") != "slot1" {
		t.Errorf("environment: %v", p.env)
	}
	text, _, err := p.box.Profile()
	if err != nil || !strings.Contains(text, "ipc-posix-sem") || !strings.Contains(text, "(remote ip)") {
		t.Errorf("profile: %v\n%s", err, text)
	}

	s.Network, s.ProxyPort, s.Semaphores = networkProxy, 3128, false
	if p, err = prepare(s, a, env, []string{"/bin/echo"}); err != nil {
		t.Fatal(err)
	}
	if p.box.Proxy != 3128 || p.box.Network || p.box.Semaphores || lookup(p.env, "https_proxy") != "http://localhost:3128" {
		t.Errorf("with a proxy: %+v %v", p.box, p.env)
	}

	for what, c := range map[string]struct {
		env     []string
		command []string
	}{
		"no command":       {env, nil},
		"no directory":     {[]string{"FOO=bar"}, []string{"/bin/echo"}},
		"another":          {[]string{"_CONDOR_SCRATCH_DIR=" + execute}, []string{"/bin/echo"}},
		"DYLD_ variables":  {append(env, "DYLD_INSERT_LIBRARIES=/x.dylib"), []string{"/bin/echo"}},
		"other than below": {[]string{"_CONDOR_SCRATCH_DIR=/private/tmp"}, []string{"/bin/echo"}},
	} {
		if _, err := prepare(s, a, c.env, c.command); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
}

// The error goes only into the job's own directory.
func TestErrorPath(t *testing.T) {
	_, dir := jobBench(t)
	uid := os.Getuid()
	if got, ok := errorPath(filepath.Join(dir, ".job_wrapper_failure"), dir, uid); !ok || got != filepath.Join(dir, ".job_wrapper_failure") {
		t.Errorf("the job's directory: %s %v", got, ok)
	}
	for _, name := range []string{"", "relative", "/private/tmp/x", filepath.Join(dir, "sub", "x"), filepath.Join(dir, ".."),
		filepath.Join(filepath.Dir(dir), "x")} {
		if got, ok := errorPath(name, dir, uid); ok {
			t.Errorf("%q: %s", name, got)
		}
	}
	if _, ok := errorPath(filepath.Join(dir, "x"), dir, uid+1); ok {
		t.Error("a directory of another account was accepted")
	}
	if _, ok := errorPath(filepath.Join(dir, "x"), "", uid); ok {
		t.Error("an error file without a directory was accepted")
	}
	// report writes no further than a link the job left there.
	link := filepath.Join(dir, ".job_wrapper_failure")
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	report(link, dir, os.ErrInvalid)
	if _, err := os.Lstat(target); err == nil {
		t.Error("report followed a symbolic link")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	report(link, dir, os.ErrInvalid)
	if data, err := os.ReadFile(link); err != nil || !regexp.MustCompile(`^htc-seatbelt: .*invalid`).Match(data) { //nolint:gosec // the test's own
		t.Errorf("%q %v", data, err)
	}
}
