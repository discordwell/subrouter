//go:build edge

package edge

import (
	"context"
	"fmt"
	"syscall"
	"time"
)

// macAndBox is a laptop with accounts of its own and a box that it knows.
func (s *Stage) macAndBox(mine, theirs []*Account) (mac, box *Machine) {
	mac, box = s.lab.machine("mac"), s.lab.machine("box").box()
	mac.up()
	box.up()
	mac.hold(mine...)
	box.hold(theirs...)
	mac.knows(box)
	return mac, box
}

// An account that chats go to first, and one that they go to when they must.
func liked(name string) *Account    { return &Account{Name: name, Week: 30, WeekRolls: hours(20)} }
func disliked(name string) *Account { return &Account{Name: name, Week: 60, WeekRolls: hours(140)} }

// until has an agent send its turn again and again, as it does by itself, for as long as it fails.
func (c *Chat) until(pause time.Duration, tries int) Answered {
	for try := 1; ; try++ {
		if a := c.turn(); a.Code == 200 || try == tries {
			return a
		}
		time.Sleep(pause)
	}
}

var boxes = []Scenario{
	{"two-machines", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box").box()
		mac.up()
		box.up()
		mac.hold(&Account{Name: "m1", Week: 95, WeekRolls: hours(90)})
		box.hold(&Account{Name: "b1", Week: 20, WeekRolls: hours(30)})
		mac.knows(box)
		c := mac.chat("s1", opus)
		c.turn()
		c.turn()
		pinned := mac.chat("s2", opus)
		pinned.pin = "b1"
		pinned.turn()
		s.set("b1", func(a *Account) { a.Week = 100 })
		c.turn()
	}},
	{"a-rented-machine", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{{Name: "b1", Week: 95, WeekRolls: hours(90)}}, []*Account{{Name: "b2", Week: 20, WeekRolls: hours(30)}})
		c := s.lab.rented("rented", one, two).chat("s1", opus)
		c.turn()
		c.turn()
		s.set(c.was, func(a *Account) { a.Week = 100 })
		c.turn()
		c.turn()
	}},
	{"no-provider-for-a-rented-machine", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{{Name: "b1", Week: 50, WeekRolls: hours(90)}}, []*Account{{Name: "b2", Week: 50, WeekRolls: hours(30)}})
		c := s.lab.rented("rented", one, two).chat("s1", opus)
		for _, how := range []error{noName, errSilent} {
			c.turn()
			s.lab.closed(Trouble{To: "provider", Err: how}, 40*time.Second)
			s.say("for 40 seconds neither box reaches the provider: %v", how)
			for range 4 { // the agent sends its turn again by itself
				time.Sleep(12 * time.Second)
				if c.turn().Code == 200 {
					break
				}
			}
			time.Sleep(time.Minute)
			c.turn()
		}
	}},
	{"a-chat-that-only-the-box-can-serve", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 50, WeekRolls: hours(30)}}, []*Account{liked("b1"), {Name: "b2", Week: 50, WeekRolls: hours(100)}})
		c := mac.chat("s1", opus)
		c.turn()
		s.set("b1", func(a *Account) { a.Week = 100 })
		s.lab.lose(mac, "api.anthropic.com", false)
		s.lab.closed(Trouble{From: mac.id, To: "provider", Err: noName}, 6*time.Minute)
		s.say("its account on the box is spent, and the laptop reaches no provider for six minutes")
		for range 3 {
			a := c.turn()
			s.say("answered within a minute: %v", a.Took < time.Minute)
			time.Sleep(5 * time.Second)
		}
	}},
	{"all-windows-roll-at-once", virtual, func(s *Stage) {
		// What happens today, and no promise. Step 16 turns it round: once a chat was refused, the account where its cache
		// is warm comes first, if it was answered there within the hour and can serve it (decided 2026-12-22).
		m1, b1 := liked("m1"), liked("b1")
		rolls := time.Now().Add(40 * time.Minute)
		m1.Five, m1.FiveRolls, b1.FiveRolls = 100, rolls, rolls
		mac, _ := s.macAndBox([]*Account{m1}, []*Account{b1})
		c := mac.chat("s1", opus)
		c.turn()
		s.set("b1", func(a *Account) { a.Five = 100 })
		c.turn()
		time.Sleep(time.Until(rolls.Add(10 * time.Second)))
		s.say("half an hour after its last answer on b1, the five hours of both accounts roll at once")
		c.turn()
	}},
	{"a-lent-turn-breaks-off", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{liked("m1")}, []*Account{disliked("b1")})
		s.lab.closed(Trouble{From: mac.id, To: "provider", Err: noName}, 40*time.Second)
		s.set("b1", func(a *Account) { a.Next = []Answer{{Slow: 20 * time.Second}} })
		time.AfterFunc(5*time.Second, func() { s.lab.lose(mac, "box", false) })
		s.say("the laptop reaches no provider for 40 seconds and lends the turn to its box. While the box works on it, the connection breaks")
		mac.chat("s1", opus).turn()
	}},
	{"a-box-cannot-renew-for-half-an-hour", virtual, func(s *Stage) {
		b1 := liked("b1")
		b1.LoginFor = 65 * time.Minute
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{b1})
		c := mac.chat("s1", opus)
		c.turn()
		time.Sleep(35 * time.Minute)
		s.mu.Lock()
		s.busyRenewals = 429
		s.mu.Unlock()
		s.lab.closed(Trouble{To: "the renewal of a login"}, 33*time.Minute) // no way is closed, and the judge knows
		s.set("b1", func(a *Account) { a.NoUsage = true })
		s.say("Anthropic puts off every renewal and every look at the limits. The box's token is good for another half an hour")
		for range 6 {
			c.turn()
			time.Sleep(4 * time.Minute)
		}
		s.say("%s", mac.states())
		time.AfterFunc(8*time.Minute, func() { s.mu.Lock(); s.busyRenewals = 0; s.mu.Unlock() })
		c.turn()
		time.Sleep(5 * time.Minute)
		s.say("the token has run out, and for some minutes it cannot be renewed")
		c.turn()
		s.say("%s", mac.states())
		time.Sleep(5 * time.Minute)
		s.set("b1", func(a *Account) { a.NoUsage = false })
		c.turn()
		s.say("%s", mac.states())
	}},
	{"a-box-cannot-renew-for-a-moment", virtual, func(s *Stage) {
		b2 := liked("b2")
		b2.LoginFor = 65 * time.Minute
		one, two := s.lab.boxes([]*Account{disliked("b1")}, []*Account{b2})
		c := s.lab.rented("rented", one, two).chat("s1", opus)
		c.turn()
		time.Sleep(time.Until(b2.expires.Add(-20 * time.Minute)))
		c.turn()
		s.lab.closed(Trouble{From: two.id, To: "platform.claude.com", Err: noName}, time.Hour)
		time.Sleep(time.Until(b2.expires.Add(time.Second)))
		time.AfterFunc(30*time.Second, func() { s.mu.Lock(); s.lab.troubles[len(s.lab.troubles)-1].Ends = time.Now(); s.mu.Unlock() })
		s.say("the login of b2 has run out, and for 30 seconds its box does not reach the place that renews it")
		c.until(10*time.Second, 6)
		time.Sleep(time.Minute)
		c.turn()
	}},
	{"a-box-over-a-thin-line", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box").box()
		s.lab.closed(Trouble{From: mac.id, To: "box", Slow: 300 * time.Millisecond}, 100*time.Hour)
		mac.up()
		box.up()
		mac.hold(disliked("m1"))
		theirs := []*Account{liked("b1")}
		for i := range 11 {
			theirs = append(theirs, disliked(fmt.Sprintf("b%d", i+2)))
		}
		box.hold(theirs...)
		mac.knows(box)
		s.say("the page of the box's twelve accounts takes longer than three seconds on this line")
		for i := range 3 {
			mac.chat(fmt.Sprintf("s%d", i), opus).turn()
			time.Sleep(time.Minute)
		}
	}},
	{"a-box-that-takes-and-never-answers", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		c := mac.chat("s1", opus)
		c.turn()
		s.lab.lose(mac, "box", true)
		s.lab.closed(Trouble{To: "box", Err: errTakes}, time.Hour)
		for i := range 3 {
			a := mac.chat(fmt.Sprintf("n%d", i), opus).until(5*time.Second, 6)
			s.say("a new chat has its answer within ten seconds: %v", a.Code == 200 && a.Took < 10*time.Second)
		}
	}},
	{"a-box-drops-out-under-a-turn", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		c := mac.chat("s1", opus)
		c.turn()
		for _, silent := range []bool{false, true} {
			s.set("b1", func(a *Account) { a.Next = []Answer{{Slow: 20 * time.Second}} })
			time.AfterFunc(5*time.Second, func() { s.lab.lose(mac, "box", silent) })
			s.say("the connection to the box ends while its account works on the turn, in silence: %v", silent)
			a := c.turn()
			s.say("its agent hears of it within a minute: %v", a.Took < time.Minute)
			c.until(10*time.Second, 3)
		}
	}},
	{"the-lid-closes-on-a-box", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		c := mac.chat("s1", opus)
		c.turn()
		s.lab.lose(mac, "box", false)
		s.lab.closed(Trouble{From: mac.id, To: "box", Err: syscall.ECONNREFUSED}, 5*time.Second)
		done := make(chan bool)
		go func() { c.turn(); close(done) }()
		time.Sleep(2 * time.Second)
		mac.lid(20 * time.Minute)
		s.say("the lid was closed for 20 minutes, right after a request to the box had failed. The box answers later than the provider")
		s.lab.closed(Trouble{From: mac.id, To: "box", Err: noName}, 90*time.Second)
		own := mac.chat("s2", opus) // the provider answers the laptop again
		own.pin = "m1"
		go own.until(time.Second, 20)
		<-done
		c.until(5*time.Second, 10)
		c.turn()
	}},
	{"the-laptop-is-offline-for-a-while", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		c, own := mac.chat("s1", opus), mac.chat("s2", opus)
		c.turn()
		own.pin = "m1"
		own.turn()
		own.pin = ""
		s.lab.lose(mac, "", true)
		s.lab.closed(Trouble{From: mac.id, Err: noName}, 17*time.Minute)
		s.say("the laptop has no network for 17 minutes, and its agents go on trying")
		s.quietly(func() {
			ended := make(chan bool)
			go func() { own.until(5*time.Second, 9); close(ended) }()
			c.until(5*time.Second, 9)
			<-ended
		})
		s.say("back: %s and %s", c.was, own.was)
		c.turn()
		own.turn()
	}},
	{"a-gateway-refuses-new-connections", virtual, func(s *Stage) {
		// The night of 2026-11-19: the building's gateway refused every new connection, and the open ones went on.
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		c, own := mac.chat("s1", opus), mac.chat("s2", opus)
		c.turn()
		own.pin = "m1"
		own.turn()
		own.pin = ""
		s.lab.closed(Trouble{From: mac.id, Err: syscall.ECONNREFUSED}, 25*time.Minute)
		s.say("for 25 minutes no new connection leaves the laptop")
		s.quietly(func() {
			ended := make(chan bool)
			go func() { own.until(10*time.Second, 12); close(ended) }()
			c.until(10*time.Second, 12)
			<-ended
		})
		s.say("afterwards: %s and %s", c.was, own.was)
		c.turn()
		own.turn()
	}},
	{"a-chat-is-placed-during-a-deploy", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		old := mac.chat("s1", opus)
		old.turn()
		n := mac.chat("s2", opus)
		n.client = old.client // a kept connection, which the leaving worker still serves
		leaving := mac.worker
		mac.up()
		n.turn()
		s.say("the new worker has read where the chats live, and then the leaving one placed s2")
		_ = leaving.down()
		time.Sleep(time.Second)
		s.set("m1", func(a *Account) { a.Week, a.WeekRolls = 10, hours(5) })
		mac.settle()
		s.say("a new chat would go to the laptop's own account now")
		n.turn()
		old.turn()
	}},
	{"a-long-answer-from-a-box", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		s.set("b1", func(a *Account) { a.Next = []Answer{{Drips: 80 * time.Second}} })
		a := mac.chat("s1", opus).turn()
		s.say("it streamed for more than five minutes: %v", a.Took > 5*time.Minute)
	}},
	{"an-answer-breaks-on-its-way-from-a-box", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		c := mac.chat("s1", opus)
		s.set("b1", func(a *Account) { a.Next = []Answer{{Drips: 2 * time.Second, Cut: true}} })
		time.AfterFunc(5*time.Second, func() { s.lab.lose(mac, "box", false) })
		a := c.turn()
		s.say("its agent can see that it broke off: %v", a.Err != nil)
		c.turn()
	}},
	{"codex-at-its-limit-and-room-on-the-box", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Codex: true, Week: 40, WeekRolls: hours(20)}}, []*Account{{Name: "b1", Codex: true, Week: 40, WeekRolls: hours(120)}})
		for _, how := range []string{"over HTTP", "on its socket"} {
			c := mac.chat("x"+fmt.Sprint(len(how)), gpt)
			turn := func() { c.turn() }
			if how == "on its socket" {
				turn = func() { c.SocketTurn() }
			}
			s.set("m1", func(a *Account) { a.Week = 40 })
			mac.settle()
			turn()
			s.set("m1", func(a *Account) { a.Week = 100 })
			s.say("%s, the laptop's account meets its limit", how)
			for range 3 {
				turn()
				time.Sleep(5 * time.Second)
			}
		}
	}},
	{"a-pin-on-a-box", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{liked("m1")}, []*Account{liked("b1"), disliked("b2")})
		for _, name := range []string{"b2", "b1", "m1"} {
			c := mac.chat("p-"+name, opus)
			c.pin = name
			c.turn()
			c.turn()
		}
	}},
	{"esc-on-a-box", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1"), liked("b2")})
		c := mac.chat("s1", opus)
		c.turn()
		for range 2 {
			s.set(c.was, func(a *Account) { a.Next = []Answer{{Slow: 10 * time.Second}} })
			ctx, stop := context.WithTimeout(context.Background(), 2*time.Second)
			c.Turn(ctx)
			stop()
			s.say("somebody pressed Esc before the first word")
			c.turn()
		}
	}},
	{"haiku-when-every-week-is-spent", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 100, WeekRolls: hours(20)}}, []*Account{{Name: "b1", Week: 100, WeekRolls: hours(60)}})
		c := mac.chat("s1", haiku)
		c.turn()
		if c.was != "" {
			s.set(c.was, func(a *Account) { a.Five = 100 })
		}
		s.say("the account that answered meets its five-hour limit")
		for range 4 {
			c.turn()
			time.Sleep(5 * time.Second)
		}
	}},
	{"fable-on-the-box", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 30, Fable: 100, WeekRolls: hours(20)}}, []*Account{{Name: "b1", Week: 40, Fable: 30, WeekRolls: hours(90)}})
		c := mac.chat("s1", fable)
		c.turn()
		c.turn()
	}},
	{"a-box-is-gone-for-good", virtual, func(s *Stage) {
		mac, one, two := s.lab.machine("mac"), s.lab.machine("one").box(), s.lab.machine("two").box()
		for _, m := range []*Machine{mac, one, two} {
			m.up()
		}
		mac.hold(disliked("m1"))
		one.hold(liked("b1"))
		two.hold(disliked("c1"))
		mac.knows(one, two)
		c := mac.chat("s1", opus)
		c.turn()
		s.lab.off(one, 10*time.Hour)
		began := time.Now()
		s.say("box one says nothing any more")
		s.quietly(func() { c.until(20*time.Second, 40) })
		s.say("about %d minutes later the chat went on with %s", 10*int(time.Since(began).Minutes()/10+0.5), c.was)
	}},
	{"one-of-two-boxes-dies", virtual, func(s *Stage) {
		mac, one, two := s.lab.machine("mac"), s.lab.machine("one").box(), s.lab.machine("two").box()
		for _, m := range []*Machine{mac, one, two} {
			m.up()
		}
		mac.hold(disliked("m1"))
		one.hold(liked("b1"))
		two.hold(disliked("c1"))
		mac.knows(one, two)
		var chats []*Chat
		for i := range 3 {
			c := mac.chat(fmt.Sprintf("s%d", i), opus)
			c.turn()
			chats = append(chats, c)
		}
		s.lab.off(one, 10*time.Hour)
		s.say("box one says nothing any more. For four minutes, a quarter of an hour later, box two cannot be asked either")
		time.AfterFunc(14*time.Minute, func() {
			s.lab.lose(mac, "two", false)
			s.lab.closed(Trouble{From: mac.id, To: "two", Err: syscall.ECONNREFUSED}, 4*time.Minute)
		})
		began := time.Now()
		s.quietly(func() {
			ended := make(chan bool)
			own := mac.chat("own", opus) // the laptop's own account shows that its network is there
			own.pin = "m1"
			go func() {
				for range 90 {
					own.turn()
					time.Sleep(time.Minute)
				}
			}()
			for _, c := range chats {
				go func() { c.until(20*time.Second, 40); ended <- true }()
			}
			for range chats {
				<-ended
			}
		})
		for _, c := range chats {
			s.say("%s went on with %s, after about %d minutes", c.name, c.was, 10*int(c.last.Sub(began).Minutes()/10+0.5))
		}
	}},
	{"the-provider-is-gone-for-the-laptop-alone", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{liked("m1")}, []*Account{disliked("b1")})
		c := mac.chat("s1", opus)
		c.turn()
		s.lab.lose(mac, "api.anthropic.com", false)
		s.lab.closed(Trouble{From: mac.id, To: "provider", Err: noName}, 3*time.Minute)
		s.say("for three minutes the laptop reaches its box and no provider")
		c.until(5*time.Second, 5)
		mac.chat("s2", opus).until(5*time.Second, 5)
		time.Sleep(4 * time.Minute)
		c.turn()
	}},
}
