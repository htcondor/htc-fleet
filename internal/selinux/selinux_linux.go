package selinux

import (
	"bytes"
	"os"

	"golang.org/x/sys/unix"
)

// Enforcing reports whether SELinux is on and enforcing.
func Enforcing() bool {
	data, err := os.ReadFile("/sys/fs/selinux/enforce")
	return err == nil && bytes.HasPrefix(data, []byte("1"))
}

// Enabled reports whether SELinux is on, enforcing or not.
func Enabled() bool {
	_, err := os.Stat("/sys/fs/selinux/enforce")
	return err == nil
}

// Domain is the type that this process runs as, such as
// unconfined_service_t, or "" without SELinux.
func Domain() string {
	data, err := os.ReadFile("/proc/self/attr/current")
	if err != nil {
		return ""
	}
	return typeOf(string(data))
}

// FileType is the type of a file's label, such as bin_t, or "". A link is
// followed.
func FileType(path string) string {
	buf := make([]byte, 256)
	n, err := unix.Getxattr(path, "security.selinux", buf)
	if err != nil {
		return ""
	}
	return typeOf(string(buf[:n]))
}
