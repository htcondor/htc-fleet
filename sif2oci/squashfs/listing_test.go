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

package squashfs

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/sif2oci/internal/siftest"
)

// TestListingsThatOverlap: directories whose listings are parts of one
// longer listing may not share any part of it, wherever each starts; parts
// that are next to each other are not shared.
func TestListingsThatOverlap(t *testing.T) {
	var long []siftest.Entry
	for k := range 10 {
		long = append(long, siftest.Entry{Name: fmt.Sprintf("n%02d", k), Inode: 4})
	}
	for _, c := range []struct {
		name string
		a, b siftest.Window
		ok   bool
	}{
		{"overlapping", siftest.Window{Of: 3, From: 0, To: 6}, siftest.Window{Of: 3, From: 3, To: 9}, false},
		{"one in the other", siftest.Window{Of: 3, From: 0, To: 10}, siftest.Window{Of: 3, From: 2, To: 4}, false},
		{"the same start", siftest.Window{Of: 3, From: 2, To: 4}, siftest.Window{Of: 3, From: 2, To: 7}, false},
		{"next to each other", siftest.Window{Of: 3, From: 0, To: 5}, siftest.Window{Of: 3, From: 5, To: 10}, true},
	} {
		// The root lists d0 and d1, whose listings are parts of that of a
		// directory that nothing lists.
		data := siftest.Build([]siftest.Inode{
			{Dir: true, Entries: []siftest.Entry{{Name: "d0", Inode: 1}, {Name: "d1", Inode: 2}}},
			{Dir: true, Window: &c.a},
			{Dir: true, Window: &c.b},
			{Dir: true, Entries: long},
			{Nlink: 10},
		}, -1)
		fs, err := Open(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		err = readAll(fs)
		if c.ok != (err == nil) || err != nil && (!errors.Is(err, ErrFormat) || !strings.Contains(err.Error(), "share a part of a listing")) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
