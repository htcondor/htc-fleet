package cache

import (
	"os"

	"golang.org/x/sys/unix"
)

// freeMB is the MB that may still be written to the file system of a folder.
func freeMB(folder string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(folder, &st); err != nil {
		return 0, &os.PathError{Op: "statvfs", Path: folder, Err: err}
	}
	return int64(st.Bavail) * int64(st.Bsize) >> 20, nil //nolint:gosec // no disk has 2^63 blocks
}
