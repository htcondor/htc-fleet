package sandbox

import (
	"strings"
	"testing"
)

func TestOptionsAddOnlyTheirRules(t *testing.T) {
	for _, c := range []struct {
		name     string
		o        Options
		has, not string
	}{
		{"plain", Options{Dir: "/e/j"}, "JOB", "iokit-open"},
		{"plain has no port", Options{Dir: "/e/j"}, "JOB", "localhost"},
		{"plain reads no device's properties", Options{Dir: "/e/j"}, "(deny iokit-get-properties)", "AGXAccelerator"},
		{"gpu", Options{Dir: "/e/j", GPU: true}, "AGXDeviceUserClient", "localhost"},
		{"proxy", Options{Dir: "/e/j", Proxy: 3128}, `(param "PROXY")`, `(param "PORT")`},
		{"plain has no semaphores", Options{Dir: "/e/j"}, "JOB", "ipc-posix-sem"},
		{"sem", Options{Dir: "/e/j", Semaphores: true}, `(allow ipc-posix-sem (ipc-posix-name-regex #"^/mp-"))`, "remote ip"},
		{"plain has no network", Options{Dir: "/e/j"}, "JOB", "AF_INET"},
		{"net", Options{Dir: "/e/j", Network: true}, "(allow network-outbound (remote ip))", "ipc-posix-sem"},
		{"net is not the job's port", Options{Dir: "/e/j", Network: true}, "mDNSResponder", "network-inbound (local ip"},
		{"one software directory", Options{Dir: "/e/j", Software: []string{"/opt/a"}}, `(subpath (param "SOFTWARE"))`, "SOFTWARE_1"},
	} {
		text, _, err := c.o.Profile()
		if err != nil {
			t.Fatal(c.name, err)
		}
		if !strings.Contains(text, c.has) || strings.Contains(text, c.not) || strings.Contains(text, ";@") {
			t.Errorf("%s: wrong rules:\n%s", c.name, text)
		}
	}
}

func TestUnsafeDirectoriesAreRefused(t *testing.T) {
	for _, dir := range []string{"", "/", "/Users", "relative/x", "/e/../Users/x", "/e/j/"} {
		if _, _, err := (Options{Dir: dir}).Profile(); err == nil {
			t.Errorf("%q was accepted", dir)
		}
	}
	// A name cannot add a rule, because it is not part of the text.
	text, params, err := (Options{Dir: `/e/x")) (allow default) ("`}).Profile()
	if err != nil || strings.Contains(text, "allow default") || params["JOB"] == "" {
		t.Error("a directory name got into the profile", err)
	}
}

func TestEverySoftwareDirectoryGetsTheSameRules(t *testing.T) {
	text, params, err := Options{Dir: "/e/j", Software: []string{"/opt/a", "/opt/b", "/usr/local/c"}}.Profile()
	if err != nil {
		t.Fatal(err)
	}
	if params["SOFTWARE"] != "/opt/a" || params["SOFTWARE_1"] != "/opt/b" || params["SOFTWARE_2"] != "/usr/local/c" {
		t.Errorf("parameters: %v", params)
	}
	for _, name := range []string{"SOFTWARE", "SOFTWARE_1", "SOFTWARE_2"} {
		for _, rule := range []string{`(subpath (param "` + name + `"))`, `(path-ancestors (param "` + name + `"))`} {
			// process-exec, file-read* and file-read-metadata each name them.
			want := 2
			if strings.HasPrefix(rule, "(path") {
				want = 1
			}
			if n := strings.Count(text, rule); n != want {
				t.Errorf("%s is there %d times, want %d", rule, n, want)
			}
		}
	}
	text, params, err = Options{Dir: "/e/j"}.Profile()
	if err != nil || params["SOFTWARE"] != noSoftware || strings.Contains(text, "SOFTWARE_1") {
		t.Errorf("without software: %v %v", err, params)
	}
	if _, _, err := (Options{Dir: "/e/j", Software: []string{"/opt/a", "relative"}}).Profile(); err == nil {
		t.Error("a relative software directory was accepted")
	}
}
