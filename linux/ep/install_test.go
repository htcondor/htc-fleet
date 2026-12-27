package ep

import (
	"os"
	"path/filepath"
	"testing"
)

// TestInstallReplacesLink: a link at the destination is replaced, and what
// it points to is left alone.
func TestInstallReplacesLink(t *testing.T) {
	dir := t.TempDir()
	from, target, to := filepath.Join(dir, "from"), filepath.Join(dir, "target"), filepath.Join(dir, "to")
	if err := os.WriteFile(from, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, to); err != nil {
		t.Fatal(err)
	}
	if !install(from, to, os.Getuid(), os.Getgid(), 0o640) {
		t.Fatal("install failed")
	}
	if b, _ := os.ReadFile(target); string(b) != "keep\n" { //nolint:gosec // the test's own file
		t.Errorf("the link's target became %q", b)
	}
	fi, err := os.Lstat(to)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o640 {
		t.Errorf("the destination is %v", fi.Mode())
	}
	if b, _ := os.ReadFile(to); string(b) != "new\n" { //nolint:gosec // the test's own file
		t.Errorf("the destination has %q", b)
	}
}
