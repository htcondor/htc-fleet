//go:build unix

package watch

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// accessed is when a file was last read or written to, in seconds since
// 1970.
func accessed(path string) (float64, bool) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, false
	}
	return float64(st.Atim.Sec) + float64(st.Atim.Nsec)/1e9, true //nolint:unconvert // int32 on some systems
}

// ownerOf is the user who owns a file.
func ownerOf(path string) (int, bool) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, false
	}
	return int(st.Uid), true
}

// asUser makes a command run as a user and group, with no other groups, and
// says whether it can.
func asUser(cmd *exec.Cmd, uid, gid int) bool {
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: uint32(uid), Gid: uint32(gid), Groups: []uint32{}, //nolint:gosec // ids from the system
	}}
	return true
}
