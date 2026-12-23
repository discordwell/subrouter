//go:build edge

package edge

import (
	"context"
	"fmt"
	"time"
)

// Situations in which a person notices a fault that somebody planted in the front on 2026-12-23 and that the net had not seen.
var unseen = []Scenario{
	{"a-connection-dies-beside-a-busy-chat", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 100, WeekRolls: hours(90)}}, []*Account{liked("b1")})
		c, busy := mac.chat("s1", opus), mac.chat("s2", opus)
		c.turn()
		busy.turn()
		s.lab.holdsUp(mac, "box", 100*time.Second)
		s.say("the open connections to the box stand still. New ones work, and another chat goes on on one of them")
		done := make(chan bool)
		go func() {
			defer close(done)
			time.Sleep(time.Second)
			s.quietly(func() {
				for range 25 {
					mac.chat("s2", opus).turn()
					time.Sleep(2 * time.Second)
				}
			})
		}()
		a := c.turn()
		<-done
		s.say("the first chat had its answer within 20 seconds: %v", a.Code == 200 && a.Took < 20*time.Second)
	}},
	{"fable-is-spent-for-a-machine-without-accounts", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{{Name: "b1", Week: 40, Fable: 100, WeekRolls: hours(90)}}, []*Account{{Name: "c1", Week: 60, Fable: 100, WeekRolls: hours(90)}})
		c := s.lab.rented("rented", one, two).chat("s1", fable)
		c.turn()
		c.turn()
	}},
	{"codex-compacts-while-its-box-restarts", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{{Name: "bx", Codex: true, Week: 20, WeekRolls: hours(60)}}, []*Account{{Name: "cx", Codex: true, Week: 60, WeekRolls: hours(120)}})
		c := s.lab.rented("rented", one, two).chat("s1", gpt)
		c.turn()
		c.compacts = true
		c.turn()
		one.stop()
		time.AfterFunc(20*time.Second, one.start)
		s.say("the chat's box restarts and is back in 20 seconds. Meanwhile Codex sends the whole chat to have it made shorter")
		c.turn()
		c.compacts = false
		c.turn()
	}},
	{"a-pinned-chat-whose-box-is-gone", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{liked("b1")}, []*Account{disliked("c1")})
		mac := s.lab.machine("mac") // with a daemon of its own: the boxes drop the name of an account that comes with a client's token (PATCHES §43)
		mac.up()
		mac.hold(&Account{Name: "m1", Week: 100, WeekRolls: hours(90)})
		mac.knows(one, two)
		c := mac.chat("s1", opus)
		c.pin = "b1"
		c.turn()
		s.lab.off(one, 30*time.Minute)
		time.Sleep(20 * time.Minute)
		s.say("the box of a pinned chat has been away for 20 minutes")
		c.turn()
		time.Sleep(5 * time.Minute)
		s.say("it is back")
		c.turn()
	}},
	{"a-path-dies-while-an-agent-behind-a-tunnel-waits", virtual, func(s *Stage) {
		one, _ := s.lab.boxes([]*Account{liked("b1")}, []*Account{disliked("c1")})
		here := s.lab.tunnelled("here", one)
		time.Sleep(time.Minute) // until the box knows its token
		c := here.chat("s1", opus)
		c.turn()
		s.set("b1", func(a *Account) { a.Next = []Answer{{Slow: 30 * time.Second}} })
		time.AfterFunc(5*time.Second, func() { s.lab.lose(here, "one", true) })
		s.say("the provider thinks for 30 seconds. Meanwhile the path from the tunnel to the box dies without a word, and new connections work")
		began := time.Now()
		_, gaveUp := c.persists()
		s.say("the agent has its answer after %d seconds, gave up: %v", int(time.Since(began).Seconds()), gaveUp)
	}},
	{"a-path-dies-under-a-codex-socket", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{{Name: "bx", Codex: true, Week: 20, WeekRolls: hours(60)}}, []*Account{{Name: "cx", Codex: true, Week: 60, WeekRolls: hours(120)}})
		rented := s.lab.rented("rented", one, two)
		c := rented.chat("s1", gpt)
		c.SocketTurn()
		s.lab.lose(rented, "one", true)
		s.lab.lose(rented, "two", true)
		s.say("the path to the boxes dies without a word under Codex's socket, and new connections work")
		a := c.SocketTurn()
		s.say("the next turn has its answer within two minutes: %v", a.Code == 200 && a.Took < 2*time.Minute)
	}},
	{"a-chat-leaves-a-full-account-and-its-agent-does-not-wait", virtual, func(s *Stage) {
		one, _ := s.lab.boxes([]*Account{liked("b1")}, []*Account{disliked("c1")})
		here := s.lab.tunnelled("here", one)
		time.Sleep(time.Minute) // until the box knows its token
		c := here.chat("s1", opus)
		c.turn()
		s.set("b1", func(a *Account) { a.Five, a.FiveRolls = 100, time.Now().Add(10*time.Minute) })
		s.set("c1", func(a *Account) { a.Next = []Answer{{Slow: 30 * time.Second}} })
		s.say("five hours are used up on the chat's account. It goes on on the other one, and its agent leaves before the answer")
		soon, leaves := context.WithTimeout(context.Background(), 10*time.Second)
		c.Turn(soon)
		leaves()
		time.Sleep(15 * time.Minute)
		s.say("the first account has room again, and the chat's cache is on the second")
		c.turn()
		c.turn()
	}},
	{"readings-are-refused-for-five-minutes", virtual, func(s *Stage) {
		s.burn = 0.005
		for n, refused := range []bool{false, true} {
			one, two := s.lab.machine(fmt.Sprintf("one%d", n)).box(), s.lab.machine(fmt.Sprintf("two%d", n)).box()
			name := func(a string) string { return fmt.Sprintf("%s-%d", a, n) }
			one.up()
			two.up()
			one.hold(&Account{Name: name("holds"), Week: 45, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_" + name("holds"), Ends: in(0.5)}}},
				&Account{Name: name("early"), Week: 45, WeekRolls: hours(40)}, disliked(name("late")))
			two.hold(&Account{Name: name("other"), Week: 50, WeekRolls: hours(90)})
			one.knows(two)
			two.knows(one)
			tunnel := s.lab.tunnelled(fmt.Sprintf("tunnel%d", n), one)
			s.watch(one)
			s.watch(two)
			time.Sleep(10 * time.Minute)
			s.say("Anthropic refuses the readings of the first box for the second five minutes: %v", refused)
			for part, when := range []string{"before", "meanwhile", "after"} {
				if part == 1 && refused {
					for _, a := range []string{"holds", "early", "late"} {
						s.set(name(a), func(a *Account) { a.Refused = []span{{time.Now(), time.Now().Add(5 * time.Minute)}} })
					}
				}
				got, chosen, known, status := map[string]int{}, 0, 0, ""
				s.quietly(func() {
					for i := range 20 {
						got[tunnel.chat(fmt.Sprintf("n%d-%d-%d", n, part, i), opus).turn().By]++
						k, c := one.knowsTheResetOf(s.account(name("holds")))
						known, chosen = known+k, chosen+c
						if i == 10 && part == 1 {
							status = one.says("status")
						}
						time.Sleep(15 * time.Second)
					}
				})
				s.say("%s: new chats go to %v. The reset is known in %d of 20 looks and its account chosen in %d", when, got, known, chosen)
				if part == 1 {
					s.say("%s", status)
				}
				time.Sleep(3 * time.Minute)
			}
		}
	}},
}
