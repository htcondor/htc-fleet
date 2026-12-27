//go:build unix

package logs

import (
	"os"
	"syscall"
)

// inode is a file's number on its file system.
func inode(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}
