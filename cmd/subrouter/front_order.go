//go:build !front_listed && !front_reversed

package main

import "github.com/discordwell/subrouter/internal/relay"

// askInOrder is for tests: which box a chat without a home asks first is up to
// its id, and a fault can hide behind that. With the tag front_listed the boxes
// are asked in the order of their list, and with front_reversed the other way
// round. The net plays its stories with each.
func askInOrder(*relay.Front) {}
