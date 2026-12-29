//go:build !linux

package selinux

// Enforcing reports whether SELinux is on and enforcing: never here.
func Enforcing() bool { return false }

// Enabled reports whether SELinux is on: never here.
func Enabled() bool { return false }

// Domain is the type that this process runs as: none here.
func Domain() string { return "" }

// FileType is the type of a file's label: none here.
func FileType(string) string { return "" }
