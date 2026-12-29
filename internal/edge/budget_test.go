//go:build edge

package edge

import (
	"fmt"
	"sync"
	"time"
)

func init() { scenarios = append(scenarios, lostFirst...) }

// What a chat costs is budget that somebody loses, and what is lost first goes first.
var lostFirst = []Scenario{
	{"the-chats-of-a-spent-account-go-on-where-there-is-room", virtual, func(s *Stage) {
		d := s.daemon("mac")
		// What a2 has left, three chats spend by the time its week rolls.
		d.hold(&Account{Name: "a1", Week: 70, WeekRolls: hours(5)}, &Account{Name: "a2", Week: 80, WeekRolls: hours(10)},
			&Account{Name: "a3", Week: 5, WeekRolls: hours(80)}, &Account{Name: "a4", Week: 20, WeekRolls: hours(100)})
		var chats []*Chat
		s.quietly(func() {
			for i := range 8 {
				chats = append(chats, d.chat(fmt.Sprintf("s%d", i), opus))
				chats[i].turn()
			}
		})
		s.set("a1", func(a *Account) { a.Week = 100 })
		s.mu.Lock()
		s.fault = func(string, int) Answer { return Answer{Slow: 10 * time.Second} }
		s.mu.Unlock()
		for _, when := range []string{"at once", "a minute later"} {
			by := map[string]int{}
			s.quietly(func() {
				var all sync.WaitGroup
				for _, c := range chats {
					all.Go(func() { c.turn() })
				}
				all.Wait()
				time.Sleep(time.Minute)
			})
			for _, c := range chats {
				by[c.was]++
			}
			s.say("a1 is spent under eight chats. They go on %s: %d on a2, %d on a3, %d on a4", when, by["a2"], by["a3"], by["a4"])
		}
	}},
	{"the-laptops-own-account-counts-as-any-other", virtual, func(s *Stage) {
		// The owner on 2026-12-28, asked whether it may stop to count double: "yes, agreed with the double rule".
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 50, WeekRolls: hours(100)}}, []*Account{{Name: "b1", Week: 40, WeekRolls: hours(90)}})
		s.say("the box's week is lost ten hours before the laptop's")
		mac.chat("s1", opus).turn()
	}},
}
