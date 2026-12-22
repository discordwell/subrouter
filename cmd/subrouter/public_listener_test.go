package main

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

func TestListenerAddressMatchRequiresCompatibleWildcard(t *testing.T) {
	tests := []struct {
		actual   string
		expected string
		want     bool
	}{
		{actual: "0.0.0.0:31415", expected: "0.0.0.0:31415", want: true},
		{actual: "127.0.0.1:31415", expected: "0.0.0.0:31415", want: false},
		{actual: "[::]:31415", expected: "0.0.0.0:31415", want: false},
		{actual: "[::]:31415", expected: "[::]:31415", want: true},
		{actual: "127.0.0.1:31415", expected: "127.0.0.1:31415", want: true},
		{actual: "127.0.0.1:31416", expected: "127.0.0.1:31415", want: false},
	}
	for _, test := range tests {
		t.Run(test.actual+"_for_"+test.expected, func(t *testing.T) {
			actual := &net.TCPAddr{}
			parsed, err := net.ResolveTCPAddr("tcp", test.actual)
			if err != nil {
				t.Fatal(err)
			}
			*actual = *parsed
			if got := listenerAddressMatches(actual, test.expected); got != test.want {
				t.Fatalf("listenerAddressMatches(%q, %q) = %t, want %t", test.actual, test.expected, got, test.want)
			}
		})
	}
}

func TestFrontSelectsConfiguredInheritedListener(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	second, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	selected, wasInherited, err := selectOrOpenFrontPublicListener(second.Addr().String(), []net.Listener{first, second}, func(string) (net.Listener, error) {
		t.Fatal("matching inherited listener fell back to a fresh bind")
		return nil, errors.New("unreachable")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer selected.Close()
	if !wasInherited || selected != second {
		t.Fatalf("selected listener = %v, inherited = %t, want inherited %v", selected.Addr(), wasInherited, second.Addr())
	}
	if connection, err := net.DialTimeout("tcp", first.Addr().String(), 50*time.Millisecond); err == nil {
		_ = connection.Close()
		t.Fatal("unselected inherited listener remained open")
	}
}

func TestFrontUsesSoleInheritedListenerAsDurableActiveAddress(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	inherited, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	opened := false
	selected, wasInherited, err := selectOrOpenFrontPublicListener("127.0.0.1:1", []net.Listener{inherited}, func(address string) (net.Listener, error) {
		opened = true
		return nil, fmt.Errorf("unexpected fresh bind at %q", address)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer selected.Close()
	if opened || !wasInherited || selected != inherited {
		t.Fatalf("selected = %v, opened = %t, inherited = %t, want sole inherited listener", selected, opened, wasInherited)
	}
}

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
