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

package ep

import (
	"context"
	"os"
	"os/exec"
	"sync"
)

// children are the processes this one started and waits for. As the first
// process of the container, it also reaps the others that are left to it.
type children struct {
	mu   sync.Mutex
	pids map[int]bool
}

func newChildren() *children { return &children{pids: map[int]bool{}} }

// start starts a command, which wait must end.
func (c *children) start(cmd *exec.Cmd) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := cmd.Start(); err != nil {
		return err
	}
	c.pids[cmd.Process.Pid] = true
	return nil
}

// wait waits for a command that start started.
func (c *children) wait(cmd *exec.Cmd) error {
	err := cmd.Wait()
	c.mu.Lock()
	delete(c.pids, cmd.Process.Pid)
	c.mu.Unlock()
	return err
}

// run runs a command to its end.
func (c *children) run(cmd *exec.Cmd) error {
	if err := c.start(cmd); err != nil {
		return err
	}
	return c.wait(cmd)
}

// quiet runs a command without its output, and reports whether it succeeded.
func (c *children) quiet(name string, args ...string) bool {
	return c.run(exec.CommandContext(context.Background(), name, args...)) == nil //nolint:gosec // fixed commands
}

// loud runs a command with this process's output.
func (c *children) loud(name string, args ...string) {
	cmd := exec.CommandContext(context.Background(), name, args...) //nolint:gosec // fixed commands
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	_ = c.run(cmd)
}
