//go:build unix

package htcep

import (
	"os"
	"syscall"
)

// deviceOf is the device of the file system a path is on.
func deviceOf(path string) (uint64, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true //nolint:unconvert,gosec // int32 on darwin; a device number is never negative
}
