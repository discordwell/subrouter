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
	{"no-fable-is-left-and-a-box-has-the-most-to-lose", virtual, func(s *Stage) {
		// Then the chat goes on as Opus where that is lost first, and stays there: its cache is one account's. Once a box has Fable
		// again it goes there as Fable. From step 10 to 2026-12-28 every such chat went to the laptop's own account.
		one, two := s.lab.boxes([]*Account{{Name: "b1", Week: 10, Fable: 100, WeekRolls: hours(50)}}, []*Account{{Name: "c1", Week: 50, Fable: 100, WeekRolls: hours(60)}})
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(&Account{Name: "m1", Week: 30, Fable: 100, WeekRolls: hours(160)})
		mac.knows(one, two)
		time.Sleep(time.Minute)
		c := mac.chat("s1", fable)
		for range 3 {
			c.turn()
			time.Sleep(5 * time.Minute)
		}
		s.set("c1", func(a *Account) { a.Week, a.WeekRolls = 10, hours(20) })
		time.Sleep(10 * time.Minute)
		s.say("a new chat would go to c1 now")
		c.turn()
		mac.restart()
		time.Sleep(10 * time.Second)
		s.say("and the laptop's daemon has restarted")
		c.turn()
		s.set("c1", func(a *Account) { a.Fable = 20 })
		time.Sleep(10 * time.Minute)
		s.say("c1 has Fable again")
		c.turn()
		c.turn()
	}},
	{"no-fable-is-left-and-one-box-is-slow-to-say-so", virtual, func(s *Stage) {
		// The two seconds that a turn has for slow boxes were over once all had answered for Fable. Then no box was asked for Opus,
		// not even the one that answers at once, and the chat stayed on the laptop's own account (found on 2026-12-29).
		one, two := s.lab.boxes([]*Account{{Name: "b1", Week: 10, Fable: 100, WeekRolls: hours(50)}}, []*Account{{Name: "c1", Week: 50, Fable: 100, WeekRolls: hours(60)}})
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(&Account{Name: "m1", Week: 30, Fable: 100, WeekRolls: hours(160)})
		mac.knows(one, two)
		time.Sleep(time.Minute)
		s.lab.net.crawls(mac.id, "two", 1500*time.Millisecond)
		s.lab.closed(Trouble{From: mac.id, To: "two", Slow: 1500 * time.Millisecond}, time.Hour) // new connections crawl too
		c := mac.chat("s1", fable)
		s.say("one box takes some seconds for each answer, and the other one, whose week is lost first, answers at once")
		c.turn()
		time.Sleep(5 * time.Minute)
		c.turn()
	}},
	{"a-title-and-a-subagent-while-fable-goes-on-as-opus-on-a-box", virtual, func(s *Stage) {
		// A title by Haiku says nothing of the model as which the chat goes on, so the chat stays with its cache. A subagent that
		// went on as Opus goes back to Fable as its chat would.
		one, two := s.lab.boxes([]*Account{{Name: "b1", Week: 10, Fable: 100, WeekRolls: hours(50)}}, []*Account{{Name: "c1", Week: 50, Fable: 100, WeekRolls: hours(60)}})
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(&Account{Name: "m1", Week: 30, Fable: 100, WeekRolls: hours(160)})
		mac.knows(one, two)
		time.Sleep(time.Minute)
		c, sub := mac.chat("s1", fable), mac.chat("s1", fable, "X-Claude-Code-Agent-Id", "agent-1", "X-Claude-Code-Agent-Type", "general-purpose")
		sub.aside = true
		c.turn()
		sub.turn()
		s.set("c1", func(a *Account) { a.Week, a.WeekRolls = 10, hours(20) })
		time.Sleep(10 * time.Minute)
		s.say("a new chat would go to c1 now. Claude Code asks Haiku for a title")
		c.small()
		time.Sleep(20 * time.Second)
		c.turn()
		sub.turn()
		s.set("m1", func(a *Account) { a.Fable = 10 })
		time.Sleep(10 * time.Minute)
		s.say("the laptop's own account has Fable again")
		sub.turn()
		c.turn()
	}},
	{"a-fork-whose-account-has-no-fable-left", virtual, func(s *Stage) {
		// A fork begins with all that its chat has said, which only the chat's account has in its cache. So it goes there as Opus,
		// though another account has Fable, and the chat's next turn goes on as Fable.
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 30, Fable: 40, WeekRolls: hours(20)}}, []*Account{{Name: "b1", Week: 60, Fable: 20, WeekRolls: hours(140)}})
		c := mac.chat("s1", fable)
		c.turn()
		s.set("m1", func(a *Account) { a.Fable = 100 })
		mac.settle()
		s.say("m1 has used up its Fable, and the box has some. The chat forks")
		fork := mac.chat("s1", fable, "X-Claude-Code-Agent-Id", "agent-1", "X-Claude-Code-Agent-Type", "fork")
		fork.aside, fork.was, fork.last = true, c.was, c.last
		fork.turn()
		s.say("the chat itself")
		c.turn()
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
	{"somebody-says-whether-to-spare-fable", virtual, func(s *Stage) {
		// The owner, 2026-12-28: "Then little flags for the thing that I described about Fable usage."
		s.burn = 0.05
		mac := s.lab.machine("mac")
		says := func(word string) {
			mac.writes(func(set map[string]any) { set["spare_scarce_models"] = word })
		}
		says("on")
		mac.up()
		mac.hold(&Account{Name: "has", Week: 40, WeekRolls: hours(60)}, &Account{Name: "out", Week: 40, Fable: 100, WeekRolls: hours(80)})
		time.Sleep(time.Hour)
		s.say("on: nobody uses Fable, and the account that has all of its own loses its week first. A new chat of Opus:")
		mac.chat("o1", opus).turn()
		s.quietly(func() {
			for range 2 * 12 {
				for i := range 4 {
					mac.chat(fmt.Sprintf("f%d", i), fable).turn()
				}
				time.Sleep(5 * time.Minute)
			}
		})
		says("off")
		mac.deploy()
		time.Sleep(time.Minute)
		s.say("off: four chats have worked for two hours with Fable, and at that pace none of it would be left. A new chat of Opus:")
		mac.chat("o2", opus).turn()
	}},
	{"a-family-that-nobody-knows-has-a-limit-of-its-own", virtual, func(s *Stage) {
		// The owner, 2026-12-28: "We want to be able to update models easily". No line of the program names Nova. The provider's page
		// shows its limit, and what was built for Fable holds for it.
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(&Account{Name: "out", Week: 40, Nova: 100, WeekRolls: hours(60)}, &Account{Name: "has", Week: 40, Nova: 30, WeekRolls: hours(80)})
		time.Sleep(time.Minute)
		s.say("out loses its week first, and has no Nova left. A chat of Nova, and one of Opus:")
		nova := mac.chat("n1", "claude-nova-1")
		nova.turn()
		mac.chat("o1", opus).turn()
		s.set("has", func(a *Account) { a.Nova = 100 })
		s.say("no account has Nova left, and has answers Opus still")
		nova.turn()
		s.set("out", func(a *Account) { a.Week = 100 })
		time.Sleep(10 * time.Minute)
		mac.chat("o2", opus).turn()
	}},
}
