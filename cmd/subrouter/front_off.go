//go:build !subrouter_front

package main

// frontCarries is on only in a build with the tag subrouter_front, which the
// tests make to run the whole program with the front in place of the daemon's
// own forward and of the relay (front_on.go).
const (
	frontCarries = false
	forTests     = ""
)
