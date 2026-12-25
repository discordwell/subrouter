//go:build edge

package edge

import (
	"context"
	"time"
)

func init() { scenarios = append(scenarios, fables...) }

// Fable has a limit of its own on each account, and spends the week besides.
var fables = []Scenario{
	{"the-only-fable-is-at-its-number-of-chats", virtual, func(s *Stage) {
		// A Pro plan takes one chat. That it has it does not mean that its Fable is gone (the net's worlds, 2026-12-23).
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 30, Fable: 100, WeekRolls: hours(90)}},
			[]*Account{{Name: "b1", Plan: "pro", Week: 40, Fable: 30, WeekRolls: hours(90)}})
		s.set("b1", func(a *Account) { a.Next = []Answer{{Drips: 20 * time.Second}} })
		first := make(chan struct{})
		go func() {
			defer close(first)
			s.quietly(func() { mac.chat("s1", fable).Turn(context.Background()) })
		}()
		time.Sleep(30 * time.Second)
		s.say("the box's account, the only one with Fable left, has the one chat that it takes")
		c := mac.chat("s2", fable)
		c.turn()
		<-first
		c.turn()
	}},
}
