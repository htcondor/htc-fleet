//go:build !linux

package sifimage

import (
	"errors"
	"os"
)

// Punch gives up a range of a file's bytes; only on Linux.
func Punch(*os.File) func(offset, length int64) error {
	return func(int64, int64) error { return errors.ErrUnsupported }
}
