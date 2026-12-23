//go:build edge

package edge

import "time"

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
		c := s.lab.rented("rented", one, two).chat("s1", opus)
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
}
