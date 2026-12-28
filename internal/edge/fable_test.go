//go:build edge

package edge

import (
	"context"
	"fmt"
	"syscall"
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
	{"the-box-with-the-only-fable-is-silent-for-a-while", virtual, func(s *Stage) {
		// 2026-11-29: 371 turns became Opus in five hours, while a box had most of a Fable meter left.
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 30, Fable: 100, WeekRolls: hours(90)}}, []*Account{{Name: "b1", Week: 40, Fable: 30, WeekRolls: hours(90)}})
		mac.chat("before", fable).turn()
		for _, away := range []time.Duration{40 * time.Second, 100 * time.Second, 20 * time.Minute} {
			s.lab.lose(mac, "box", false)
			s.lab.closed(Trouble{To: "box", Err: syscall.ECONNREFUSED}, away)
			a := mac.chat(fmt.Sprint("away-", away), fable).turn()
			s.say("the box, which alone has Fable left, is away for %v: a new chat of Fable has its answer within four minutes %v", away, a.Took < 4*time.Minute)
			time.Sleep(30 * time.Minute)
		}
	}},
	{"a-new-fable-runs-short-and-is-forgotten-again", virtual, func(s *Stage) {
		// The owner, 2026-12-25: "I'm sure that Anthropic will release a new Fable model again ... Ideally subrouter will Just Work because
		// it's looking at Fable quotas and once that starts being a rate-limiting factor all the fable preservation code kicks in!"
		s.burn = 0.05
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 80, Fable: 100, WeekRolls: hours(164)}},
			[]*Account{{Name: "has", Week: 40, WeekRolls: hours(60)}, {Name: "out", Week: 40, Fable: 100, WeekRolls: hours(80)}})
		opusGoes := func(id, when string) {
			s.say("%s. A new chat of Opus:", when)
			mac.chat(id, opus).turn()
		}
		time.Sleep(time.Hour)
		opusGoes("o1", "nobody uses Fable, and the account that has all of its own loses its week first")
		s.quietly(func() {
			for range 2 * 12 {
				for i := range 4 {
					mac.chat(fmt.Sprintf("f%d", i), "claude-fable-6").turn()
				}
				time.Sleep(5 * time.Minute)
			}
		})
		opusGoes("o2", "four chats have worked for two hours with a Fable that came out today, and at that pace none of it would be left")
		s.say("a new chat of that Fable:")
		mac.chat("f9", "claude-fable-6").turn()
		time.Sleep(8 * time.Hour)
		opusGoes("o3", "nobody has used Fable for eight hours")
	}},
}
