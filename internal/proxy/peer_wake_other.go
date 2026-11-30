//go:build !unix

package proxy

import "os/exec"

// killProcessGroupOnCancel leaves exec's own cancel, which kills the command
// alone.
func killProcessGroupOnCancel(*exec.Cmd) {}
