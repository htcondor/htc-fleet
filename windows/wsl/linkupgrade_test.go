package wsl

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// rootFS is a gzipped tar of files, name to text.
func rootFS(t *testing.T, files ...[2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, f := range files {
		h := &tar.Header{Name: f[0], Mode: 0o755, Size: int64(len(f[1])), Typeflag: tar.TypeReg}
		if strings.HasSuffix(f[0], "/") {
			h.Typeflag, h.Size = tar.TypeDir, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(f[1])); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReadLink(t *testing.T) {
	for _, name := range []string{"usr/lib/htc-wsl/htc-wsl-link", "./usr/lib/htc-wsl/htc-wsl-link"} {
		fs := rootFS(t, [2]string{"usr/", ""}, [2]string{"usr/lib/htc-wsl/htc-zygote", "zygote"}, [2]string{name, "the link"})
		got, err := ReadLink(t.Context(), bytes.NewReader(fs))
		if err != nil || string(got) != "the link" {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	if _, err := ReadLink(t.Context(), bytes.NewReader(rootFS(t, [2]string{"usr/lib/htc-wsl/htc-zygote", "zygote"}))); err == nil {
		t.Error("found a link in a root file system without one")
	}
	if _, err := ReadLink(t.Context(), bytes.NewReader(rootFS(t, [2]string{"usr/lib/htc-wsl/htc-wsl-link/", ""}))); err == nil {
		t.Error("took a directory")
	}
	if _, err := ReadLink(t.Context(), strings.NewReader("not gzip")); err == nil {
		t.Error("read a link from what is not a gzipped tar")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	fs := rootFS(t, [2]string{"usr/lib/htc-wsl/htc-wsl-link", "the link"})
	if _, err := ReadLink(ctx, bytes.NewReader(fs)); !errors.Is(err, context.Canceled) {
		t.Errorf("read with its context ended: %v", err)
	}
}

func TestUpgradedLink(t *testing.T) {
	for _, c := range []struct {
		out      string
		err      error
		replaced bool
		ok       bool
	}{
		{"replaced\n", nil, true, true},
		{"current", nil, false, true},
		{"c\x00u\x00r\x00r\x00e\x00n\x00t\x00\n", nil, false, true},
		{"received a link with the digest 00", errors.New("exit status 3"), false, false},
		{"", nil, false, false},
		{"something else", nil, false, false},
	} {
		replaced, err := UpgradedLink(c.out, c.err)
		if replaced != c.replaced || (err == nil) != c.ok {
			t.Errorf("%q, %v: %v, %v", c.out, c.err, replaced, err)
		}
	}
}

// TestLinkUpgradeScript runs the script with sh, on a link in a directory of
// the test's own.
func TestLinkUpgradeScript(t *testing.T) {
	args := UpgradeLinkArgs("d")
	if args[len(args)-1] != LinkProgram || args[5] != "/bin/sh" {
		t.Fatalf("%q", args)
	}
	// wsl.exe takes each argument on one line.
	for _, a := range args {
		if strings.ContainsAny(a, "\r\n") {
			t.Errorf("an argument of wsl.exe has a line break: %q", a)
		}
	}
	// The script runs in the distribution. A Windows sh, such as Git's, takes
	// Windows paths that the script does not.
	if runtime.GOOS == "windows" {
		t.Skip("the script runs in the distribution, not on Windows")
	}
	for _, p := range []string{"sh", "sha256sum", "cut", "sync"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skipf("no %s here", p)
		}
	}
	script := args[7]
	// A space in the path, for the script's quoting.
	dir := filepath.Join(t.TempDir(), "a dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "htc-wsl-link")
	run := func(data []byte, digest string) (bool, error) {
		cmd := exec.CommandContext(t.Context(), "sh", "-c", script, "sh", digest, link) //nolint:gosec // the script under test
		cmd.Stdin = bytes.NewReader(data)
		out, err := cmd.CombinedOutput()
		return UpgradedLink(string(out), err)
	}
	read := func() string {
		data, err := os.ReadFile(link) //nolint:gosec // the test's own
		if err != nil {
			return "(" + err.Error() + ")"
		}
		return string(data)
	}
	v1, v2 := []byte("link 1\n"), bytes.Repeat([]byte("link 2\n"), 100000)

	if replaced, err := run(v1, Digest(v1)); !replaced || err != nil || read() != string(v1) {
		t.Fatalf("installing: %v, %v, %q", replaced, err, read())
	}
	if info, err := os.Stat(link); err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("the link: %v, %v", info, err)
	}
	if replaced, err := run(v1, Digest(v1)); replaced || err != nil {
		t.Errorf("the same link: %v, %v", replaced, err)
	}
	// Cut short on the way: the link stays as it was.
	if replaced, err := run(v2[:1000], Digest(v2)); replaced || err == nil || read() != string(v1) {
		t.Errorf("a link cut short: %v, %v, %q", replaced, err, read())
	}
	if replaced, err := run(v2, Digest(v2)); !replaced || err != nil || read() != string(v2) {
		t.Errorf("a new link: %v, %v", replaced, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Errorf("left in the directory: %v, %v", entries, err)
	}
}
