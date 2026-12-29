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
	{"accounts-that-end-together-share-the-chats", virtual, func(s *Stage) {
		// The owner, 2026-12-28, with three accounts that ended within 15 hours: "every time I manage to burn an account into the
		// ground, it's not great". These have no five hours, as most of Claude's have none since December.
		left := func(name string, used, rolls float64) *Account {
			return &Account{Name: name, Codex: true, Meters: weekFirst, Week: used, WeekRolls: hours(rolls)}
		}
		mac, _ := s.macAndBox([]*Account{left("m1", 40, 9), left("m2", 0, 30)}, []*Account{left("b1", 60, 10), left("b2", 80, 11)})
		s.mu.Lock()
		s.fault = func(string, int) Answer { return Answer{Slow: 15 * time.Second} }
		s.mu.Unlock()
		by, chats := map[string]int{}, make([]*Chat, 12)
		s.quietly(func() {
			var all sync.WaitGroup
			for i := range chats {
				chats[i] = mac.chat(fmt.Sprintf("s%d", i), gpt)
				all.Go(func() { chats[i].turn() })
				time.Sleep(time.Second)
			}
			all.Wait()
		})
		for _, c := range chats {
			by[c.was]++
		}
		s.say("60%% of a week are left on m1, 40%% on b1 and 20%% on b2 for 9 to 11 hours, and a week on m2 for 30. Twelve chats at once: %v", by)
	}},
	{"the-laptops-own-account-counts-as-any-other", virtual, func(s *Stage) {
		// The owner on 2026-12-28, asked whether it may stop to count double: "yes, agreed with the double rule".
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 50, WeekRolls: hours(100)}}, []*Account{{Name: "b1", Week: 40, WeekRolls: hours(90)}})
		s.say("the box's week is lost ten hours before the laptop's")
		mac.chat("s1", opus).turn()
	}},
}
