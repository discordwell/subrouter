package relay

import (
	"net"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// What the kernel does with a connection on which nothing is confirmed cannot be
// played on one Mac without root: its own packets are never lost. So this reads
// what the kernel was told about a connection to a box. By itself it goes on
// trying for many minutes.
func TestASilentBoxIsGivenUpOnAMac(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	b, err := NewBox(At{Address: "https://box.example.com", Pin: strings.Repeat("e", 64)}, pinnedTo)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := b.dialTCP(t.Context(), "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	dropAfter := -1
	_ = raw.Control(func(fd uintptr) {
		dropAfter, err = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_RXT_CONNDROPTIME)
	})
	if err != nil || dropAfter != int(silentAfter.Seconds()) {
		t.Errorf("a silent connection is dropped after %d seconds (%v), want %v", dropAfter, err, silentAfter)
	}
}
