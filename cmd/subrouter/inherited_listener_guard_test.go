package main

import (
	"net"
	"testing"
)

type fakeAddr struct{ network, addr string }

func (a fakeAddr) Network() string { return a.network }
func (a fakeAddr) String() string  { return a.addr }

// A worker may serve a socket that systemd or its supervisor opened, whatever --addr says: under a supervisor that is a file, and the
// guard that read it asked no token of anybody. So the address that is served counts, and one that nobody can read counts as open.
func TestInheritedListenerNeedsToken(t *testing.T) {
	for addr, want := range map[net.Addr]bool{
		fakeAddr{"unix", "/run/subrouter/worker.sock"}:  false,
		fakeAddr{"unixpacket", "/run/subrouter/w.sock"}: false,
		fakeAddr{"tcp", "127.0.0.1:31415"}:              false,
		fakeAddr{"tcp", "[::1]:31415"}:                  false,
		fakeAddr{"tcp", "100.64.10.1:31415"}:            true,
		fakeAddr{"tcp", "0.0.0.0:31415"}:                true,
		fakeAddr{"tcp", "[::]:31415"}:                   true,
		fakeAddr{"tcp", "box.example:31415"}:            true,
		fakeAddr{"tcp", "not-an-address"}:               true,
		nil:                                             true,
	} {
		if got := inheritedListenerNeedsToken(addr); got != want {
			t.Errorf("%v needs a token: %v, want %v", addr, got, want)
		}
	}
}

// Without any token nobody could use a public address, so serve does not start with one and says how to mint a token. Asked of the
// check itself: were it gone, serve would start a daemon here and never come back.
func TestPublicListenerRefusesWithoutAProxyToken(t *testing.T) {
	for _, c := range []struct {
		addr          string
		token, starts bool
	}{{"0.0.0.0:31416", false, false}, {"0.0.0.0:31416", true, true}, {"", false, true}} {
		if err := publicListenerRefusal(c.addr, c.token); (err == nil) != c.starts {
			t.Errorf("public_listen %q, a token: %v: %v", c.addr, c.token, err)
		}
	}
}

// Whoever writes 0.0.0.0 opens IPv4 and nothing else, though Go would open both.
func TestFreshIPv4WildcardListenerDoesNotBecomeDualStack(t *testing.T) {
	listener, err := openFreshPublicListener("0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if address := listener.Addr().(*net.TCPAddr); address.IP.To4() == nil {
		t.Fatalf("0.0.0.0 opens %v", address)
	}
}
