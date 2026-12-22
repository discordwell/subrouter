//go:build front_listed

package main

import "github.com/discordwell/subrouter/internal/relay"

func askInOrder(front *relay.Front) {
	front.Order = func(boxes []*relay.Box) []*relay.Box { return boxes }
}
