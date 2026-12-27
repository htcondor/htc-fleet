package ep

import (
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/linux/htcep"
)

// reap reaps the processes that have ended and were left to this one by
// their parents, as they end and every ten seconds.
func (c *children) reap() {
	ended := make(chan os.Signal, 1)
	signal.Notify(ended, syscall.SIGCHLD)
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		c.reapOrphans()
		select {
		case <-ended:
		case <-tick.C:
		}
	}
}

func (c *children) reapOrphans() {
	c.mu.Lock()
	defer c.mu.Unlock()
	me := os.Getpid()
	paths, _ := filepath.Glob("/proc/[0-9]*/stat")
	for _, p := range paths {
		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(p)))
		if err != nil || c.pids[pid] {
			continue
		}
		stat, ok := htcep.Read(p)
		if !ok {
			continue
		}
		// pid (name) state parent ...: the name may have spaces and parentheses.
		fields := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
		if len(fields) < 2 || fields[0] != "Z" || fields[1] != strconv.Itoa(me) {
			continue
		}
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
	}
}
