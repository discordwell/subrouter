//go:build !linux

package relay

import (
	"syscall"
	"time"
)

// giveUpAfter is Linux's alone. Elsewhere the system's own limit ends a send
// that nobody confirms, and keep-alives a silent wait for the answer.
func giveUpAfter(time.Duration) func(network, address string, conn syscall.RawConn) error { return nil }
