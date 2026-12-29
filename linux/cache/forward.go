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

package cache

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/linux/logs"
)

// perMinute are the lines of Pelican's that go to the log in a minute.
const perMinute = 60

// forward copies Pelican's messages to the log, without what "logs" leaves
// out, and not too many.
func forward(r io.Reader, out io.Writer) {
	started := time.Now()
	in := bufio.NewReader(r)
	minute, count := int64(0), 0
	for {
		raw, err := in.ReadBytes('\n')
		if len(raw) > 0 {
			now := int64(time.Since(started) / time.Minute)
			if now == minute {
				count++
			} else {
				count = 1
			}
			minute = now
			line := logs.Clean("pelican", strings.ToValidUTF8(strings.TrimRight(string(raw), "\n"), "\uFFFD"))
			if line != "" && count <= perMinute {
				_, _ = fmt.Fprintf(out, "pelican: %s\n", line)
			}
		}
		if err != nil {
			return
		}
	}
}
