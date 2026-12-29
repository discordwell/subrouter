package standby

import (
	"context"
	"net"
	"syscall"
)

// NoRoute has the box refuse every connection, as a tailnet address does on a
// machine that is not on that tailnet.
func (b *Box) NoRoute() {
	b.transport.DialContext = func(_ context.Context, network, _ string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.EHOSTUNREACH}
	}
}
