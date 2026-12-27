package dockerwrap

import (
	"context"
	"os/signal"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// dieWithParent makes this program end when the starter does: an evicted
// job's download must not go on. The context ends with SIGTERM. The calling
// goroutine stays on its thread, which must be the one that runs Docker.
func dieWithParent() (context.Context, func()) {
	runtime.LockOSThread()
	_ = unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGTERM), 0, 0, 0)
	return signal.NotifyContext(context.Background(), syscall.SIGTERM)
}
