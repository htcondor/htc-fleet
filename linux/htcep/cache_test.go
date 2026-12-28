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

import (
	"fmt"
	"testing"
)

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

func TestCacheUnfilled(t *testing.T) {
	here, ok := deviceOf(t.TempDir())
	if !ok {
		t.Skip("no device numbers here")
	}
	status := func(t float64, size, used int64, ready bool, dev uint64) string {
		r := "False"
		if ready {
			r = "True"
		}
		return fmt.Sprintf("Time = %g\nSizeMb = %d\nUsedMb = %d\nReady = %s\nDevice = %d\n", t, size, used, r, dev)
	}
	for _, c := range []struct {
		why, status string
		want        int64
	}{
		{"no cache", "", 0},
		{"running", status(99, 500, 120, true, here), 380},
		{"Pelican does not run", status(99, 0, 120, false, here), 0},
		{"the cache does not run", status(20, 500, 120, true, here), 0},
		{"another disk", status(99, 500, 120, true, here+1), 0},
		{"no device", "Time = 99\nSizeMb = 500\nUsedMb = 120\nReady = True\n", 0},
	} {
		if got := unfilled(c.status, 100, here); got != c.want {
			t.Errorf("%s: %d, want %d", c.why, got, c.want)
		}
	}
	// The startd offers what is free when it starts, less RESERVED_DISK and
	// this: the same whether the cache is empty, half full or full.
	freeEmpty, reserved := int64(300*1024), int64(100*1024)
	for _, used := range []int64{0, 50 * 1024, 100 * 1024} {
		if got := freeEmpty - used - reserved - unfilled(status(99, 100*1024, used, true, here), 100, here); got != 100*1024 {
			t.Errorf("with %d MB used the startd offers %d MB", used, got)
		}
	}
}
