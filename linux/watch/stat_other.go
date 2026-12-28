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
