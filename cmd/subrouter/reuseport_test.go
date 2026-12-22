//go:build linux || darwin

package main

import (
	"context"
	"net"
	"testing"
)

// A box that changes its unit runs two processes at once, and each binds
// --public-addr itself. Without SO_REUSEPORT the second cannot bind the port.
func TestPublicListenerPortIsShareableBetweenProcesses(t *testing.T) {
	lc := net.ListenConfig{Control: setReusePort}

	first, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("first process could not bind: %v", err)
	}
	defer first.Close()
	addr := first.Addr().String()

	second, err := lc.Listen(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("second process could not bind %s: %v", addr, err)
	}
	defer second.Close()

	// Negative control: a listener WITHOUT the option must be refused. If this
	// succeeds, the port was shareable for some other reason and the assertion
	// above proves nothing about SO_REUSEPORT.
	plain, err := net.Listen("tcp", addr)
	if err == nil {
		plain.Close()
		t.Fatal("a plain bind also succeeded -- this test does not actually " +
			"exercise SO_REUSEPORT")
	}
}
