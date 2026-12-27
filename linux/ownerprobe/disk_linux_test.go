package ownerprobe

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFreeMB(t *testing.T) {
	dir := t.TempDir()
	got, err := freeMB(dir)
	if err != nil {
		t.Fatal(err)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}
	if want := int64(st.Bavail) * st.Frsize >> 20; got < want-64 || got > want+64 { //nolint:gosec // a test
		t.Errorf("%d MB free, want about %d", got, want)
	}
	if _, err := freeMB(filepath.Join(dir, "missing")); err == nil {
		t.Error("free space where there is no file system")
	}
}
