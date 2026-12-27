package ownerprobe

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// freeMB is the MB free to others than root on the file system a path is on.
func freeMB(path string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("statvfs %s: %w", path, err)
	}
	size := st.Frsize
	if size == 0 {
		size = st.Bsize
	}
	return int64(st.Bavail) * size >> 20, nil //nolint:gosec // blocks of a file system fit
}
