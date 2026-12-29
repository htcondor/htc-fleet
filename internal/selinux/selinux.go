// Package selinux tells whether SELinux confines this process, and how.
package selinux

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
)

// typeOf returns the type of an SELinux context, such as init_t in
// system_u:system_r:init_t:s0, or "".
func typeOf(context string) string {
	parts := strings.SplitN(strings.TrimRight(context, "\x00\n"), ":", 4)
	if len(parts) < 3 {
		return ""
	}
	return parts[2]
}

// Explain adds to an error of a connection that was refused with EACCES the
// domain that this process runs as, if SELinux is enforcing: SELinux, not
// the file's mode, may have refused it.
func Explain(err error) error {
	if err == nil || !errors.Is(err, syscall.EACCES) || !Enforcing() {
		return err
	}
	if domain := Domain(); domain != "" {
		return fmt.Errorf("%w (SELinux is enforcing and htc-zygote runs as %s)", err, domain)
	}
	return err
}
