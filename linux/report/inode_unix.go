//go:build unix

package report

import (
	"io/fs"
	"syscall"
)

// inodeOf is a file's inode.
func inodeOf(fi fs.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Ino), true //nolint:unconvert // narrower on some systems
}
