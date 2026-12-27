//go:build !unix

package watch

import "os/exec"

// accessed is when a file was last read or written to, in seconds since
// 1970.
func accessed(string) (float64, bool) { return 0, false }

// ownerOf is the user who owns a file.
func ownerOf(string) (int, bool) { return 0, false }

// asUser makes a command run as a user and group, with no other groups, and
// says whether it can.
func asUser(*exec.Cmd, int, int) bool { return false }
