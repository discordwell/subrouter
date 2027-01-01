package agy

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// Apart gives a process a console of its own that nobody sees, so that it goes on when the command that started it ends.
func Apart(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}
