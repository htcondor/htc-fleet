// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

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
