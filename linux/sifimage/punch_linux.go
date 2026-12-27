package sifimage

import (
	"os"

	"golang.org/x/sys/unix"
)

// Punch gives up a range of a file's bytes, which then read as zeros; the
// file keeps its size.
func Punch(f *os.File) func(offset, length int64) error {
	return func(offset, length int64) error {
		return unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, offset, length) //nolint:gosec // a file descriptor
	}
}
