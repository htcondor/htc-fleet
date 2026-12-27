//go:build unix

package cache

import (
	"os"
	"syscall"
)

// device is the device of the file system that a path is on.
func device(path string) (uint64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, nil
	}
	return uint64(st.Dev), nil //nolint:unconvert,gosec // int32 on darwin; a device number
}

// blocks is the number of 512-byte blocks that a file takes up, or 0.
func blocks(path string) int64 {
	var st syscall.Stat_t
	if syscall.Lstat(path, &st) != nil {
		return 0
	}
	return st.Blocks
}
