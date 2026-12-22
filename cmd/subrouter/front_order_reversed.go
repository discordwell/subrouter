//go:build front_reversed && !front_listed

package main

import (
	"slices"

	"github.com/discordwell/subrouter/internal/relay"
)

func askInOrder(front *relay.Front) {
	front.Order = func(boxes []*relay.Box) []*relay.Box {
		slices.Reverse(boxes)
		slices.SortStableFunc(boxes, func(a, b *relay.Box) int {
			if a.Here != nil {
				return -1
			}
			if b.Here != nil {
				return 1
			}
			return 0
		})
		return boxes
	}
}
