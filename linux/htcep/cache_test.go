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

package htcep

import "testing"

func TestCacheRoom(t *testing.T) {
	for _, c := range []struct{ size, reserved, free, used, want int64 }{
		{100, 1000, 5000, 0, 100}, // its size
		{100, 1000, 1100, 0, 50},  // half of what is free above what is reserved
		{100, 1000, 1010, 90, 90}, // what it has, it may keep
		{100, 1000, 500, 0, 0},
		{0, 1000, 5000, 0, 0},
	} {
		if got := CacheRoom(c.size, c.reserved, c.free, c.used); got != c.want {
			t.Errorf("CacheRoom(%d, %d, %d, %d) = %d, want %d", c.size, c.reserved, c.free, c.used, got, c.want)
		}
	}
}
