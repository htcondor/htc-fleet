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

package ownerprobe

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// freeMB is the MB free to others than root on the file system a path is on.
func freeMB(path string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("statvfs %s: %w", path, err)
	}
	size := st.Frsize
	if size == 0 {
		size = st.Bsize
	}
	return int64(st.Bavail) * size >> 20, nil //nolint:gosec // blocks of a file system fit
}
