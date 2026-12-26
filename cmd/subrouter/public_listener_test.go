package main

import (
	"net"
	"testing"
)

func TestFreshIPv4WildcardListenerDoesNotBecomeDualStack(t *testing.T) {
	listener, err := openFreshPublicListener("0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || address.IP.To4() == nil {
		t.Fatalf("fresh IPv4 wildcard listener address = %v, want IPv4", listener.Addr())
	}
}
