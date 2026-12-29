package front

import (
	"io"
	"net"
	"testing"
	"time"
)

// A worker under a supervisor from before 2026-12-27 learns only from this line who calls, and by that address it
// decides who may administer it. A connection without the line is dropped, and the next one is served.
func TestTheCallersAddressComesThroughAnOlderSupervisor(t *testing.T) {
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := NewProxyProtocolListener(base)
	defer listener.Close()
	for _, sent := range []string{"GET / HTTP/1.1\r\n", "PROXY TCP4 192.0.2.10 198.51.100.20 43210 31415\r\nhello"} {
		client, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(client, sent)
		_ = client.(*net.TCPConn).CloseWrite()
		defer client.Close()
	}
	_ = base.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second))
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	said, err := io.ReadAll(server)
	if from, to := server.RemoteAddr().String(), server.LocalAddr().String(); from != "192.0.2.10:43210" || to != "198.51.100.20:31415" || string(said) != "hello" || err != nil {
		t.Fatalf("%s calls %s and says %q (%v)", from, to, said, err)
	}
}
