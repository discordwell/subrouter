package relay

import (
	"context"
	"net"
	"net/http"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// What the kernel does with a connection on which nothing is confirmed cannot be
// played on one Mac without root: its own packets are never lost. So this reads
// what the kernel was told about a connection that the relay opened.
func TestASilentBoxIsGivenUpOnAMac(t *testing.T) {
	r, address := oneBox(t, func(http.ResponseWriter, *http.Request) {})
	transport, dropAfter := r.boxes[0].transport, -1
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		raw, err := conn.(syscall.Conn).SyscallConn()
		if err != nil {
			return nil, err
		}
		_ = raw.Control(func(fd uintptr) {
			dropAfter, err = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_RXT_CONNDROPTIME)
		})
		return conn, err
	}
	if status, answer := sendTurn(t, address, []byte(`{}`)); status != http.StatusOK {
		t.Fatalf("%d %q", status, answer)
	}
	if dropAfter != 60 {
		t.Errorf("a connection on which the box confirms nothing is dropped after %d seconds, want 60; 0 is the system's many minutes", dropAfter)
	}
}
