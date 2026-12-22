//go:build !linux

package main

import "net"

func removeStoredFrontListener(net.Addr) error {
	return nil
}
