package sifimage

import (
	"os"
	"syscall"
)

// changed is whether a file's change time differs between two looks.
func changed(a, b os.FileInfo) bool {
	sa, ok1 := a.Sys().(*syscall.Stat_t)
	sb, ok2 := b.Sys().(*syscall.Stat_t)
	return !ok1 || !ok2 || sa.Ctim != sb.Ctim || sa.Ino != sb.Ino
}
