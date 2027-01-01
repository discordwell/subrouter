//go:build !windows

package agy

import (
	"os/exec"
	"syscall"
)

// Apart gives a process a session of its own. It has no terminal, goes on when the command that started it ends, and at the end of its
// context all that it has started ends with it: a wrapper of agy would leave the real one behind.
func Apart(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if c.Cancel != nil {
		c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	}
}
