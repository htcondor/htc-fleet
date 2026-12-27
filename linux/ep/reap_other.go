//go:build !linux

package ep

// reap does nothing where the container cannot run.
func (c *children) reap() {}
