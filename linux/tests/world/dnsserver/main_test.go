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

package main

import (
	"encoding/hex"
	"net/netip"
	"testing"
)

func TestAnswer(t *testing.T) {
	for _, c := range []struct{ query, answer string }{
		// cm.test, type A: the address
		{"12340100000100000000000002636d04746573740000010001",
			"12348180000100010000000002636d04746573740000010001c00c000100010000003c000419010203"},
		// type AAAA: no answer
		{"12340100000100000000000002636d047465737400001c0001",
			"12348180000100000000000002636d047465737400001c0001"},
	} {
		query, err := hex.DecodeString(c.query)
		if err != nil {
			t.Fatal(err)
		}
		answer, ok := Answer(query, netip.MustParseAddr("25.1.2.3"))
		if !ok || hex.EncodeToString(answer) != c.answer {
			t.Errorf("%s: %x", c.query, answer)
		}
	}
	if _, ok := Answer([]byte("\x12\x34\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x02cm"), netip.MustParseAddr("25.1.2.3")); ok {
		t.Error("a query without the end of its name is answered")
	}
}
