//go:build !linux && !darwin

package relay

import (
	"syscall"
	"time"
)

// giveUpAfter is for Linux and macOS. Elsewhere the system's own limit ends a
// send that nobody confirms, and keep-alives a silent wait for the answer.
func giveUpAfter(time.Duration) func(network, address string, conn syscall.RawConn) error { return nil }
