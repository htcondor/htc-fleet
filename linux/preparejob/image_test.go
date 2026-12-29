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

package preparejob

import "testing"

func TestTheFileOfAnImage(t *testing.T) {
	for url, want := range map[string]string{
		"x.sif":                        "x.sif",
		"osdf:///chtc/x.sif":           "x.sif",
		"https://h.org/a/x.sif?t=1#f":  "x.sif",
		"pelican://[::1]:8443/x.sif":   "x.sif",
		"C:x":                          "x",
		"https://h/dir/imag\u00e9.sif": "imag\u00e9.sif",
		"a b.sif":                      "a b.sif",
		"https://h/a%20b.sif":          "a%20b.sif",
	} {
		if got := imageFile(url); got != want {
			t.Errorf("%q: %q", url, got)
		}
	}
}
