package runsif

import (
	"os"
	"testing"
)

func TestASIFJobGetsTheCacheOnlyWhereTheWrapperGaveIt(t *testing.T) {
	d := t.TempDir()
	was := cache
	cache = d
	defer func() { cache = was }()
	for value, want := range map[string]bool{"": false, "unix://x,+": true} {
		t.Setenv("HTC_EP_PELICAN_CACHE", value)
		command := apptainer("/s", "")
		found := false
		for i := range command[1:] {
			found = found || command[i] == "-B" && command[i+1] == d
		}
		if found != want {
			t.Errorf("%q: %q", value, command)
		}
	}
}

func TestWhereTheJobRuns(t *testing.T) {
	if got := apptainer("/s", "/srv"); got[len(got)-6] != "-B" || got[len(got)-5] != "/s:/srv" || got[len(got)-3] != "/srv" {
		t.Errorf("%q", got)
	}
}

func TestTheJobsAd(t *testing.T) {
	path := t.TempDir() + "/.job.ad"
	text := "Cmd = \"/bin/a\\\\b\\\"c\"\r\nTransferExecutable = false\rContainerImage = \"x.sif\"\nX\nEmpty = \"\nOne = \"é\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	ad, err := jobAd(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"cmd": `/bin/a\b"c`, "transferexecutable": "false", "containerimage": "x.sif", "empty": "", "one": ""}
	for k, v := range want {
		if ad[k] != v {
			t.Errorf("%s: %q", k, ad[k])
		}
	}
	if len(ad) != len(want) {
		t.Errorf("%q", ad)
	}
}

func TestTheFileOfAnImage(t *testing.T) {
	for url, want := range map[string]string{
		"x.sif":                       "x.sif",
		"osdf:///chtc/x.sif":          "/chtc/x.sif",
		"https://h.org/a/x.sif?t=1#f": "/a/x.sif",
		"http://h.org/a;p/x.sif;q":    "/a;p/x.sif",
		"file:a;b":                    "a;b",
		"\x00 docker://h:5000/a/b:1":  "/a/b:1",
		"C:x":                         "x",
		"1:x":                         "x",
		"pelican://[::1]:8443/x.sif":  "/x.sif",
		"https://[v1.x]/a":            "/a",
	} {
		if got, err := urlPath(url); err != nil || got != want {
			t.Errorf("%q: %q, %v", url, got, err)
		}
	}
	for _, url := range []string{"https://[::1/x", "https://::1]/x", "https://[1.2.3.4]/x", "https://a[::1]/x", "https://[::1]a/x",
		"https://[vz.x]/a", "https://h\uff03x/a"} {
		if got, err := urlPath(url); err == nil {
			t.Errorf("%q: %q", url, got)
		}
	}
}
