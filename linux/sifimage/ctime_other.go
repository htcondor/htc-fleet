//go:build !linux

package sifimage

import "os"

// changed is whether a file's modification time differs between two looks.
func changed(a, b os.FileInfo) bool { return !a.ModTime().Equal(b.ModTime()) }
