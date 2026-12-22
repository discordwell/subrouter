//go:build linux || darwin

package main

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// setReusePort sets SO_REUSEPORT on the public listener's socket.
//
// It lets two processes of the service hold --public-addr at once, which is how
// a box changes from one unit to another without closing the port: the bridge
// (ops/deploy/lightsail/deploy-box.sh, PATCHES section 151.3) serves beside
// the old process, and then beside the new one. Under a supervisor the port is
// the supervisor's, and its workers bind nothing.
//
// Linux requires every socket in a SO_REUSEPORT group to share an effective
// UID, so this does not let an unprivileged process steal the port.
func setReusePort(_, _ string, c syscall.RawConn) error {
	var sockErr error
	if err := c.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	}); err != nil {
		return err
	}
	return sockErr
}
