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
