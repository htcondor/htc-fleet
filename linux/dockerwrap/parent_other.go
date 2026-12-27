//go:build !linux

package dockerwrap

import (
	"context"
	"os/signal"
	"syscall"
)

// dieWithParent ends the context with SIGTERM.
func dieWithParent() (context.Context, func()) {
	return signal.NotifyContext(context.Background(), syscall.SIGTERM)
}
