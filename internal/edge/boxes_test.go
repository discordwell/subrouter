//go:build edge

package edge

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/discordwell/subrouter/internal/models"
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

// shows is the headers in which a word stands.
func shows(h http.Header, word string) (names []string) {
	for name, v := range h {
		if strings.Contains(strings.Join(v, " "), word) {
			names = append(names, name+": "+v[0])
		}
	}
	return names
}

// forgetsTokens is a box that has no list of the machines that may ask it, as while the list is written anew.
func (m *Machine) forgetsTokens(d time.Duration) {
	list := filepath.Join(m.home, ".subrouter/access-tokens.json")
	text := must1(os.ReadFile(list))
	if !strings.Contains(string(text), "for-mac") {
		return // it has forgotten them already
	}
	m.lab.closed(Trouble{To: "the tokens of " + m.name}, d) // no way is closed, and the judge knows
	must(os.WriteFile(list, []byte(`{"tokens":[]}`), 0o600))
	time.AfterFunc(d, func() { must(os.WriteFile(list, text, 0o600)) })
}

// macAndTwo is a laptop with two boxes, and an account on each.
func (s *Stage) macAndTwo(mine, first, second *Account) (mac, one, two *Machine) {
	mac, one, two = s.lab.machine("mac"), s.lab.machine("one").box(), s.lab.machine("two").box()
	for i, m := range []*Machine{mac, one, two} {
		m.up()
		m.hold([]*Account{mine, first, second}[i])
	}
	mac.knows(one, two)
	return mac, one, two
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
	{"a-rented-machine", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{{Name: "b1", Week: 95, WeekRolls: hours(90)}}, []*Account{{Name: "b2", Week: 20, WeekRolls: hours(30)}})
		c := s.lab.rented("rented", one, two).chat("s1", opus)
		c.turn()
		c.turn()
		s.set(c.was, func(a *Account) { a.Week = 100 })
		c.turn()
		c.turn()
	}},
	{"both-boxes-start-anew-under-a-chat", virtual, func(s *Stage) {
		// Found in world 35 of late-answers on 2026-12-29: the box that had given the chat away had forgotten that, and took it back
		// from the one that had answered it.
		one, two := s.lab.boxes([]*Account{disliked("b1")}, []*Account{liked("c1")})
		c := s.lab.rented("rented", one, two).chat("s1", opus)
		c.turn()
		one.restart()
		two.restart()
		s.say("box one gave the chat to box two. Then both were started anew")
		time.Sleep(5 * time.Minute)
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
	{"where-the-time-of-a-turn-goes", virtual, func(s *Stage) {
		// The owner asked on 2026-12-28 how fast this can get, and the log says what a turn waits for. Whoever moves a part of
		// the turn sees here that its time is still counted where it belongs. No agent is told any of it.
		mac, _ := s.macAndBox([]*Account{liked("m1")}, []*Account{disliked("b1")})
		for _, name := range []string{"m1", "b1"} {
			s.set(name, func(a *Account) { a.Next = []Answer{{Slow: 3 * time.Second, Drips: 200 * time.Millisecond}} })
			s.say("the provider thinks for three seconds and then says something every 200 ms")
			mac.chat("s-"+name, opus).turn()
			log, _ := os.ReadFile(mac.log.Name())
			s.say("the log on where the time went: %s", regexp.MustCompile(`session=s-` + name + ` .*took="(.*)"`).FindSubmatch(log)[1])
			s.set("m1", func(a *Account) { a.Week = 100 })
			mac.settle()
		}
	}},
	{"a-box-refuses-while-another-is-slow", virtual, func(s *Stage) {
		// docs/design/offers.md: a turn with a place waits two seconds. On 2026-12-28 one new chat in nine waited longer, since the
		// slow box was asked twice, and two of them six seconds, since it was asked again after each refusal of another one.
		one, two := s.lab.boxes([]*Account{liked("b1"), {Name: "b2", Week: 40, WeekRolls: hours(25)}}, []*Account{disliked("c1")})
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(disliked("m1"))
		mac.knows(one, two)
		s.lab.lose(mac, "two", true)
		s.lab.closed(Trouble{From: mac.id, To: "two", Err: errTakes}, 20*time.Second)
		own := one.chat("own", opus)
		own.pin = "b1"
		time.AfterFunc(time.Second, func() {
			s.set("b1", func(a *Account) { a.Week = 100 })
			own.turn()
		})
		s.say("a box says nothing. While a new chat waits for it, the account that another box has offered is used up")
		a := mac.chat("s1", opus).turn()
		s.say("answered by %s after %d tenths of a second", a.By, a.Took.Round(100*time.Millisecond)/(100*time.Millisecond))
	}},
	{"the-lid-opens-after-hours-and-the-box-has-room-again", virtual, func(s *Stage) {
		// While the laptop sleeps nobody has the box read its accounts. What it knew then refuses a chat for longer than is true, so
		// it reads them before it says no (found on 2026-12-29 in world 12 of two-boxes).
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{{Name: "b1", Week: 10, WeekRolls: hours(20), Five: 60, FiveRolls: hours(3)}})
		s.say("60%% of the box's five hours went in the first two, so a new chat stays off it")
		mac.chat("s1", opus).turn()
		mac.lid(2 * time.Hour)
		time.Sleep(5 * time.Second) // the laptop has a network again, and has not read the box's page yet
		s.say("the lid was closed for two hours, and nobody used the box. What is left there is enough for its last hour")
		mac.chat("s2", opus).turn()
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
	{"new-chats-begin-on-a-full-line", virtual, func(s *Stage) {
		// 2026-12-27, four times: the building's line was full, and the box had not taken a Codex chat within three seconds.
		// So it went to the laptop's one login, which had nothing left, while the box had six with a full week. Another login of
		// the same box is no reason to give the box less time to take the chat.
		mac, box := s.macAndBox([]*Account{{Name: "m1", Week: 60, WeekRolls: hours(140)}, {Name: "mg", Codex: true, Week: 100, WeekRolls: hours(140)}},
			[]*Account{liked("b1"), {Name: "bg", Codex: true, Week: 5, WeekRolls: hours(140)}, {Name: "bh", Codex: true, Week: 5, WeekRolls: hours(150)}})
		mac.chat("before", opus).turn() // so that the ways to the box are open
		for _, lag := range []time.Duration{2 * time.Second, 9 * time.Second} {
			s.lab.net.crawls(mac.id, "box", lag)
			s.lab.closed(Trouble{From: mac.id, To: "box", Slow: lag}, 10*time.Minute)
			s.say("now %v pass before a kilobyte of the box's words is here", lag)
			for _, sockets := range []bool{false, true} {
				c := mac.chat(fmt.Sprintf("gpt-%v-%v", lag, sockets), gpt)
				c.sockets = sockets
				a := c.turn()
				s.say("a new chat of Codex, on a socket %v, began on %s, within a minute %v", sockets, c.was, a.Took < time.Minute)
			}
			c := mac.chat(fmt.Sprint("claude-", lag), opus)
			a := c.turn()
			s.say("a new one of Claude, which has room here too, began on %s, within fifteen seconds %v", c.was, a.Took < 15*time.Second)
			time.Sleep(10 * time.Minute)
		}
		_ = box
	}},
	{"new-chats-begin-while-a-gateway-refuses-new-connections", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1"), {Name: "mg", Codex: true, Week: 100, WeekRolls: hours(140)}},
			[]*Account{liked("b1"), {Name: "bg", Codex: true, Week: 5, WeekRolls: hours(140)}})
		mac.chat("before", opus).turn()
		s.lab.closed(Trouble{From: mac.id, Err: syscall.ECONNREFUSED}, 25*time.Minute)
		s.say("for 25 minutes no new connection leaves the laptop, and the open ones go on")
		for i := range 3 {
			c, g := mac.chat(fmt.Sprint("claude-", i), opus), mac.chat(fmt.Sprint("gpt-", i), gpt)
			a, b := c.turn(), g.turn()
			s.say("both new chats have their answer within five seconds: %v", max(a.Took, b.Took) < 5*time.Second)
			time.Sleep(4 * time.Minute)
		}
	}},
	{"new-chats-begin-while-the-box-is-away-for-a-moment", virtual, func(s *Stage) {
		// Only the box has anything left, and its silence is known when the chat comes. The laptop's daemon gives the chat its place
		// there once the box is back, and the front, which held it for silent in the same turn, goes.
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 100, WeekRolls: hours(140)}, {Name: "mg", Codex: true, Week: 100, WeekRolls: hours(140)}},
			[]*Account{liked("b1"), {Name: "bg", Codex: true, Week: 5, WeekRolls: hours(140)}})
		before := mac.chat("before", opus)
		before.turn()
		for _, away := range []time.Duration{10 * time.Second, 40 * time.Second} {
			for _, model := range []string{opus, gpt} {
				s.lab.lose(mac, "box", false)
				s.lab.closed(Trouble{To: "box", Err: syscall.ECONNREFUSED}, away)
				var waits sync.WaitGroup
				waits.Go(func() { before.turn() })
				time.Sleep(3 * time.Second)
				c := mac.chat(fmt.Sprint(model, away), model)
				a := c.turn()
				waits.Wait()
				s.say("the box is away for %v: a new chat of %s began on %s, within 15 seconds of its return %v", away, model, c.was, a.Took < away+15*time.Second)
				time.Sleep(20 * time.Minute)
			}
		}
	}},
	{"both-boxes-are-away-for-an-evening", virtual, func(s *Stage) {
		// The owner, 2026-12-29: "find out, since that is a real evening at the owner's home." When the lid opened there, each reading of
		// the laptop's accounts was hours old and no box answered. The first turn of every chat then waited a minute for the boxes,
		// though the accounts had been read again after two seconds.
		mac, one, two := s.macAndTwo(disliked("m1"), liked("b1"), liked("c1"))
		mac.hold(&Account{Name: "mg", Codex: true, Week: 60, WeekRolls: hours(140)})
		one.hold(&Account{Name: "bg", Codex: true, Week: 30, WeekRolls: hours(20)})
		mac.chat("before", opus).turn()
		away := func(d time.Duration) { s.lab.off(one, d); s.lab.off(two, d) }
		begins := func(kind string, n int, within time.Duration) {
			c := mac.chat(fmt.Sprint(kind, n), map[bool]string{true: gpt, false: opus}[strings.HasPrefix(kind, "codex")])
			turn := c.turn
			switch kind {
			case "subagent":
				turn = mac.chat("before", opus, "X-Claude-Code-Agent-Id", fmt.Sprint("agent-", n)).turn
			case "codex-socket":
				turn = c.SocketTurn
			}
			a := turn()
			s.say("a new %s has its answer in time: %v", kind, a.Code == 200 && a.Took < within)
		}
		kinds := []string{"chat", "subagent", "codex", "codex-socket"}
		for n, kind := range kinds {
			away(3*time.Hour + 10*time.Minute)
			mac.lid(3 * time.Hour)
			s.say("the lid opens after three hours, and no box answers")
			time.Sleep(6 * time.Second) // until the network is there
			begins(kind, n, 5*time.Second)
			time.Sleep(15 * time.Minute)
		}

		away(time.Hour)
		for _, name := range []string{"m1", "mg"} {
			s.set(name, func(a *Account) { a.NoUsage = true })
		}
		for _, m := range models.Versions(models.Fable) {
			s.unserved = append(s.unserved, m.ID) // the daemon's question of one token gets no answer either
		}
		s.say("the boxes are away for an hour, and nobody can read how much the laptop's accounts have left")
		time.Sleep(20 * time.Minute)
		for n, kind := range kinds {
			mac.restart()
			begins(kind, n+4, 15*time.Second)
		}
		time.Sleep(40 * time.Minute)
		s.say("the boxes are back")
		begins("chat", 8, 5*time.Second)

		time.Sleep(20 * time.Minute)
		s.set("m1", func(a *Account) { a.Week = 100 })
		away(30 * time.Second)
		s.say("the laptop's account is used up, which nobody has read, and the boxes are away for half a minute")
		begins("chat", 9, 45*time.Second)
	}},
	{"an-account-that-goes-last", virtual, func(s *Stage) {
		// On a line of 750 KB/s each new chat on the laptop's own account sent all of its text and pictures up at once, and filled the
		// line for hours. A box that answers late over a full line is no reason to begin there, or the line stays full.
		mac, one, two := s.macAndTwo(liked("m1"), disliked("b1"), &Account{Name: "c1", Week: 60, WeekRolls: hours(150)})
		mac.hold(&Account{Name: "mg", Codex: true, Week: 30, WeekRolls: hours(20)})
		one.hold(&Account{Name: "bg", Codex: true, Week: 60, WeekRolls: hours(140)})
		two.hold(&Account{Name: "cg", Codex: true, Week: 60, WeekRolls: hours(150)})
		runs := mac.chat("before", opus)
		runs.turn()
		all, n := []string{"chat", "subagent", "codex", "codex-socket"}, 0
		begin := func(within time.Duration, kinds ...string) {
			var on []string
			s.quietly(func() {
				for _, kind := range kinds {
					n++
					c := mac.chat(fmt.Sprint(kind, n), map[bool]string{true: gpt, false: opus}[strings.HasPrefix(kind, "codex")])
					if kind == "subagent" {
						c = mac.chat("before", opus, "X-Claude-Code-Agent-Id", fmt.Sprint("agent-", n))
					}
					c.sockets = kind == "codex-socket"
					a := c.turn()
					where := "a box"
					if by := s.account(a.By); by == nil || by.machine == mac.id {
						where = "the laptop"
					}
					on = append(on, fmt.Sprintf("%s on %s", kind, where))
					if a.Took > within {
						on[len(on)-1] += fmt.Sprintf(" after %v", a.Took.Round(time.Second))
					}
				}
			})
			s.say("new ones begin within %v: %s", within, strings.Join(on, ", "))
		}
		begin(5*time.Second, all...)

		for _, name := range []string{"m1", "mg"} {
			mac.goesLast(s.account(name))
		}
		time.Sleep(3 * time.Second)
		s.say("he has the laptop's accounts go last\n%s", mac.says("status", "--why"))

		full := func(used float64, names ...string) {
			for _, name := range names {
				s.set(name, func(a *Account) { a.Week = used })
			}
			one.settle()
			two.settle()
		}
		crawls := func(lag time.Duration) {
			for _, box := range []string{"one", "two"} {
				s.lab.closed(Trouble{From: mac.id, To: box, Slow: lag}, 10*time.Minute)
				s.lab.net.crawls(mac.id, box, lag)
			}
			s.say("the line is full: %d seconds pass before a kilobyte of a box's words is here", int(lag.Seconds()))
		}
		begin(5*time.Second, all...)
		runs.turn()
		crawls(5 * time.Second)
		begin(15*time.Second, all...)
		time.Sleep(10 * time.Minute)

		full(100, "c1", "cg")
		s.say("the accounts of two are used up")
		begin(5*time.Second, all...)
		crawls(3 * time.Second)
		time.AfterFunc(time.Second, func() { s.lab.net.holdsUp(mac.id, "one", 7*time.Second) })
		s.say("and what the laptop sends after the offer of one is on its way for longer than a box has where another account will do")
		begin(20*time.Second, "chat")
		s.lab.net.holdsUp(mac.id, "one", 7*time.Second)
		named := mac.chat("named", opus, "X-Subrouter-Preferred-Account-ID", "m1").turn()
		s.say("one whose launch names m1 begins within 3 seconds: %v", named.Took < 3*time.Second)
		time.Sleep(10 * time.Minute)

		full(100, "b1", "bg")
		s.say("and those of one")
		begin(5*time.Second, all...)
		runs.turn()

		full(60, "b1", "bg", "c1", "cg")
		s.lab.off(one, 30*time.Minute)
		s.lab.off(two, 30*time.Minute)
		s.say("they have room again, and no box answers")
		begin(15*time.Second, all...)
		runs.turn()

		time.Sleep(35 * time.Minute)
		s.say("the boxes are back")
		begin(5*time.Second, all...)
		moves := mac.chat("moves", opus)
		moves.turn()
		s.set(moves.was, func(a *Account) { a.Week = 100 })
		s.say("%s is used up", moves.was)
		moves.turn()
		runs.turn()
	}},
	{"a-box-dies-between-its-offer-and-the-turn", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1"), {Name: "mg", Codex: true, Week: 100, WeekRolls: hours(140)}},
			[]*Account{liked("b1"), {Name: "bg", Codex: true, Week: 5, WeekRolls: hours(140)}})
		mac.chat("before", opus).turn()
		for _, away := range []time.Duration{20 * time.Second, 10 * time.Minute} {
			for _, model := range []string{opus, gpt} {
				s.lab.net.crawls(mac.id, "box", 4*time.Second)
				s.lab.closed(Trouble{From: mac.id, To: "box", Slow: 4 * time.Second}, 2*time.Second) // new connections crawl too

				time.AfterFunc(time.Second, func() { // its offer is on the way, and the question to take the chat gets no answer
					s.lab.lose(mac, "box", true)
					s.lab.closed(Trouble{To: "box", Err: errSilent}, away)
				})
				c := mac.chat(fmt.Sprint(model, away), model)
				a := c.until(5*time.Second, 20)
				s.say("the box is away for %v just after its offer: a new chat of %s began on %s, the last try within 90 seconds %v", away, model, c.was, a.Took < 90*time.Second)
				time.Sleep(20 * time.Minute)
			}
		}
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
	{"a-box-whose-answer-begins-late", virtual, func(s *Stage) {
		// The box is fine, and so is the way to it. The provider thinks for longer than usual before it says a word.
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		for _, room := range []bool{true, false} {
			if !room {
				s.set("m1", func(a *Account) { a.Week = 100 })
				mac.settle()
			}
			for _, running := range []bool{false, true} {
				for late, words := range []string{"forty", "ninety"} {
					c := mac.chat(fmt.Sprintf("s%v%v%d", room, running, late), opus)
					if running {
						c.turn()
						time.Sleep(10 * time.Second)
					}
					s.say("the laptop itself has room: %v. The chat has begun before: %v. The provider's answer on the box begins after %s seconds", room, running, words)
					s.set("b1", func(a *Account) { a.Next = []Answer{{Slow: time.Duration(40+50*late) * time.Second}} })
					c.turn()
					s.set("b1", func(a *Account) { a.Next = nil })
					time.Sleep(3 * time.Minute)
				}
			}
		}
	}},
	{"nobody-may-look-at-the-limits-for-an-hour", virtual, func(s *Stage) {
		// Every answer says in its headers how much is used, so nobody has to look.
		mac, box := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		c := mac.chat("s1", opus)
		c.turn()
		for _, name := range []string{"m1", "b1"} {
			s.set(name, func(a *Account) { a.NoUsage = true })
		}
		s.say("Anthropic refuses every look at the limits. A chat works on, and every ten minutes a new one begins")
		for i := range 6 {
			for range 5 {
				time.Sleep(2 * time.Minute)
				c.turn()
			}
			n := mac.chat(fmt.Sprintf("n%d", i), opus)
			if n.turn(); n.was != "b1" {
				s.judge.broke(weekSpentToTheEnd, "a new chat went to %s, whose week goes on for days, and not to b1, which loses 70%% of its week tomorrow", n.was)
			}
		}
		s.say("the laptop: %s", mac.states())
		s.say("the box: %s", box.states())
	}},
	{"a-turn-arrives-long-after-it-was-sent", virtual, func(s *Stage) {
		// The connection stands still and then goes on, while a new one works. Whoever sends the turn again must know that
		// the first copy will not run.
		mac, box := s.macAndBox([]*Account{{Name: "m1", Week: 100, WeekRolls: hours(90)}}, []*Account{liked("b1"), disliked("b2")})
		c := mac.chat("s1", opus)
		c.turn()
		for _, d := range []time.Duration{8 * time.Second, 25 * time.Second, 70 * time.Second} {
			s.lab.holdsUp(mac, box.name, d)
			began := time.Now()
			c.turn()
			s.say("the connection stood still for %d seconds. The answer came within a minute and a half: %v", int(d.Seconds()), time.Since(began) < 90*time.Second)
			time.Sleep(3 * time.Minute)
		}
	}},
	{"a-box-is-updated-while-it-thinks", virtual, func(s *Stage) {
		// The turn runs in the old process, and whoever asks for it on a new connection meets the new one.
		mac, box := s.macAndBox([]*Account{{Name: "m1", Week: 100, WeekRolls: hours(90)}}, []*Account{liked("b1"), disliked("b2")})
		c := mac.chat("s1", opus)
		c.turn()
		for _, late := range []time.Duration{12 * time.Second, 28 * time.Second} {
			s.set("b1", func(a *Account) { a.Next = []Answer{{Slow: late}} })
			time.AfterFunc(2*time.Second, box.deploy)
			c.turn()
			s.say("the box was updated two seconds after the turn, whose answer began after %d seconds", int(late.Seconds()))
			time.Sleep(3 * time.Minute)
		}
	}},
	{"nobody-can-ask-the-box-while-it-thinks", virtual, func(s *Stage) {
		// The connection with the turn is fine. Whoever wants to ask on a new one gets nowhere, and that says nothing about the turn.
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 100, WeekRolls: hours(90)}}, []*Account{liked("b1"), disliked("b2")})
		c := mac.chat("s1", opus)
		c.turn()
		for _, err := range []error{syscall.ECONNREFUSED, errSilent} {
			s.set("b1", func(a *Account) { a.Next = []Answer{{Slow: 25 * time.Second}} })
			time.AfterFunc(2*time.Second, func() { s.lab.closed(Trouble{From: mac.id, To: "box", Err: err}, time.Minute) })
			c.turn()
			s.say("the box thought for 25 seconds, and nobody could reach it on a new connection: %v", err)
			time.Sleep(3 * time.Minute)
		}
	}},
	{"a-box-sleeps-while-it-has-a-turn", virtual, func(s *Stage) {
		mac, box := s.macAndBox([]*Account{{Name: "m1", Week: 100, WeekRolls: hours(90)}}, []*Account{liked("b1"), disliked("b2")})
		c := mac.chat("s1", opus)
		c.turn()
		s.set("b1", func(a *Account) { a.Next = []Answer{{Slow: 20 * time.Second}} })
		time.AfterFunc(2*time.Second, func() {
			s.say("the machine with the box sleeps for a quarter of an hour, while the provider thinks about a turn")
			s.lab.off(box, 15*time.Minute)
			box.lid(15 * time.Minute)
		})
		c.until(5*time.Second, 30)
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
			time.Sleep(time.Minute) // new chats rank an account last for a while after a refusal
			turn()
			s.set("m1", func(a *Account) { a.Week = 100 })
			s.say("%s, the laptop's account meets its limit", how)
			for range 3 {
				turn()
				time.Sleep(5 * time.Second)
			}
			if how == "on its socket" { // and back, where only the laptop knows of the other account
				s.set("m1", func(a *Account) { a.Week = 40 })
				mac.settle()
				time.Sleep(time.Minute)
				s.set("b1", func(a *Account) { a.Week = 100 })
				s.say("%s, the box's account meets its limit, and the laptop's has room again", how)
				turn()
				turn()
			}
		}
	}},
	{"codex-at-its-limit-while-the-other-account-runs-low", virtual, func(s *Stage) {
		// 70% of the five hours of one account went in three of them. So it takes no new chat while another one can, and it takes
		// the one that has no other place. Nobody but the client can send the turn of a socket again.
		for n, at := range []string{"laptop", "box"} {
			name := func(a string) string { return fmt.Sprintf("%s-%d", a, n) }
			mac, box := s.lab.machine(name("mac")), s.lab.machine(name("box")).box()
			mac.up()
			box.up()
			spent, low := &Account{Name: name("spent"), Codex: true, Week: 40, WeekRolls: hours(20)}, &Account{Name: name("low"), Codex: true, Week: 40, WeekRolls: hours(120)}
			on := map[string][2]*Machine{"laptop": {mac, box}, "box": {box, mac}}[at]
			on[0].hold(spent)
			on[1].hold(low)
			mac.knows(box)
			c := mac.chat(name("s"), gpt)
			c.SocketTurn()
			s.set(low.Name, func(a *Account) { a.Five, a.FiveRolls = 70, time.Now().Add(2*time.Hour) })
			on[1].settle()
			time.Sleep(time.Minute)
			s.set(spent.Name, func(a *Account) { a.Week = 100 })
			s.say("the account on the %s meets its limit, and the other one runs low", at)
			c.SocketTurn()
			c.SocketTurn()
			mac.chat(name("new"), gpt).SocketTurn()
			mac.leaves()
			box.leaves()
		}
	}},
	{"a-chat-leaves-its-account-on-a-box-that-has-another", virtual, func(s *Stage) {
		weeks := func(name string) []*Account {
			return []*Account{{Name: name, Codex: true, Week: 30, WeekRolls: hours(20)}, {Name: name + "-late", Codex: true, Week: 60, WeekRolls: hours(140)}}
		}
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Codex: true, Week: 40, WeekRolls: hours(30)}}, weeks("b1"))
		http, socket := mac.chat("http", gpt), mac.chat("socket", gpt)
		http.turn()
		socket.SocketTurn()
		s.set("b1", func(a *Account) { a.Week = 100 })
		s.say("the week of b1 is used up. m1 on the laptop loses its week next, and the other account of the box long after")
		socket.SocketTurn()
		http.turn()
	}},
	{"a-chat-leaves-a-box-that-knows-another-one", virtual, func(s *Stage) {
		mac, one, two := s.macAndTwo(&Account{Name: "m1", Week: 40, WeekRolls: hours(30)}, liked("b1"), disliked("c1"))
		one.knows(two)
		two.knows(one)
		first, second := mac.chat("first", opus), mac.chat("second", opus)
		first.turn()
		second.turn()
		s.set("b1", func(a *Account) { a.Week = 100 })
		s.say("the week of b1 is used up. Its box knows the other one, whose c1 loses its week long after m1 on the laptop")
		first.turn()
		s.say("now the box has found that out")
		second.turn()
	}},
	{"no-account-of-a-box-is-left-to-try", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1"), disliked("b2")})
		c := mac.chat("s1", opus)
		c.turn()
		s.set("b2", func(a *Account) { a.BarredTurns = true })
		s.set("b1", func(a *Account) { a.Pauses = time.Now().Add(30 * time.Second) })
		s.say("b1 has too many requests at once and rests for half a minute, and the provider lets nobody in with b2")
		c.turn()
	}},
	{"a-box-lends-a-turn-while-its-account-rests", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 40, WeekRolls: hours(60)}}, []*Account{liked("b1"), disliked("b2")})
		c := mac.chat("s1", opus)
		c.turn()
		time.Sleep(5 * time.Minute)
		s.set("b1", func(a *Account) { a.Pauses = time.Now().Add(40 * time.Second) })
		s.say("b1 rests for 40 seconds. For a new chat m1 on the laptop comes next, and b2 on the box long after")
		c.turn()
		time.Sleep(time.Minute)
		s.say("b1 takes turns again")
		c.turn()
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
	{"a-name-on-a-box", virtual, func(s *Stage) {
		mac, box := s.macAndBox([]*Account{liked("harbor")}, []*Account{disliked("meadow"), {Name: "lantern", Week: 50, WeekRolls: hours(80)}})
		mac.says("status") // the laptop reads the page of its box, as it does every few minutes
		chat := mac.starts("claude", "meadow")
		first := chat("s1")
		first.turn()
		chat("s2").turn()
		chat("s1", "X-Claude-Code-Agent-Id", "agent-1").turn()
		s.set("meadow", func(a *Account) { a.Week = 100 })
		s.say("the week of meadow is used up")
		first.turn()
		s.set("meadow", func(a *Account) { a.Week, a.WeekRolls = 0, hours(168) })
		box.settle()
		time.Sleep(6 * time.Minute)
		s.say("meadow has a new week")
		first.turn()
		time.Sleep(2 * time.Hour)
		s.say("and two hours later")
		first.turn()
		chat("s3").turn()
		s.lab.off(box, time.Hour)
		time.Sleep(3 * time.Minute)
		s.say("the box is silent for an hour")
		mac.starts("claude", "run", "meadow")("s4").turn()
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
	{"a-chat-waits-for-its-box-while-its-cache-lives", virtual, func(s *Stage) {
		mac, one, _ := s.macAndTwo(disliked("m1"), liked("b1"), disliked("c1"))
		long, short, idle := mac.chat("long", opus), mac.chat("short", opus), mac.chat("idle", opus)
		short.short = true
		for _, c := range []*Chat{long, short, idle} {
			c.turn()
		}
		s.lab.off(one, 100*time.Minute)
		began := time.Now()
		s.say("box one says nothing for 100 minutes. One chat asked for the cache of an hour, one for that of five minutes, and nobody works on a third")
		s.quietly(func() {
			var all sync.WaitGroup
			for _, c := range []*Chat{long, short} {
				all.Go(func() { c.until(20*time.Second, 40) })
			}
			all.Wait()
			time.Sleep(time.Until(began.Add(90 * time.Minute)))
			idle.turn()
		})
		waited := func(c *Chat) int { return 5 * int(c.last.Sub(began).Minutes()/5) }
		s.say("the first went on with %s after more than %d minutes, the second with %s after more than %d, the third at once with %s when its person came back", long.was, waited(long), short.was, waited(short), idle.was)
		time.Sleep(20 * time.Minute)
		s.say("the box is back, and the chats stay where they went")
		long.turn()
		idle.turn()
	}},
	{"a-lid-is-no-silence-of-a-box", virtual, func(s *Stage) {
		mac, one, _ := s.macAndTwo(disliked("m1"), liked("b1"), disliked("c1"))
		long, short := mac.chat("long", opus), mac.chat("short", opus)
		short.short = true
		long.turn()
		short.turn()
		mac.lid(50 * time.Minute)
		s.lab.refuses(one, 4*time.Minute)
		time.Sleep(10 * time.Second) // until the laptop has a network again
		s.say("the lid was closed for 50 minutes. Box one refuses for the first four after it. The chat with the cache of an hour waits, and that of five minutes goes to the other box")
		short.until(5*time.Second, 5)
		long.until(5*time.Second, 5)
	}},
	{"a-box-is-away-for-twenty-minutes", virtual, func(s *Stage) {
		mac, box := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		mac.chat("s1", opus).turn()
		says := func() (since string, asked bool) {
			for line := range strings.Lines(mac.says("status")) {
				if _, at, found := strings.Cut(line, "no answer since "); found && !strings.HasPrefix(line, "look at box") {
					since = at[:len("15:04")]
				}
				asked = asked || strings.HasPrefix(line, "look at box")
			}
			return since, asked
		}
		s.lab.off(box, 20*time.Minute)
		s.quietly(func() { time.Sleep(time.Minute); says(); time.Sleep(9 * time.Minute) })
		before, early := says()
		mac.restart()
		s.quietly(func() { time.Sleep(time.Minute); says(); time.Sleep(8 * time.Minute) })
		after, late := says()
		s.say("the box is away, and after ten minutes the laptop's daemon starts anew. sr status says since when the box gave no answer: %v, and the same after the start: %v. It asks to look at the box after 10 minutes: %v, after 19: %v",
			before != "", before == after, early, late)
		s.quietly(func() { time.Sleep(3 * time.Minute); says(); time.Sleep(time.Minute) })
		since, still := says()
		s.say("the box is back. sr status says that it is away: %v, and asks to look at it: %v", since != "", still)
	}},
	{"a-box-whose-handshakes-break", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		c := mac.chat("s1", opus)
		c.turn()
		s.lab.lose(mac, "box", false)
		s.lab.closed(Trouble{From: mac.id, To: "box", Err: errBreaks}, 40*time.Second)
		s.say("the box restarts: for 40 seconds each connection to it breaks before a word was said")
		c.turn()
	}},
	{"nobody-has-room-and-a-box-is-gone", virtual, func(s *Stage) {
		mac, one, _ := s.macAndTwo(&Account{Name: "m1", Week: 100, WeekRolls: hours(90)}, liked("b1"), &Account{Name: "c1", Week: 100, WeekRolls: hours(70)})
		s.lab.off(one, 10*time.Hour)
		s.say("box one is gone, and it had the only account with room")
		s.quietly(func() { mac.chat("s0", opus).until(20*time.Second, 60) })
		time.Sleep(5 * time.Minute)
		a := mac.chat("s1", opus).turn()
		if s.say("a new chat is refused within a minute: %v", a.Took < time.Minute); a.Took >= time.Minute {
			s.judge.broke(silentBox, "a turn waited %v for a box that had been gone for half an hour, and nobody else had room", a.Took.Round(time.Second))
		}
	}},
	{"a-chat-moves-while-the-daemon-is-replaced", virtual, func(s *Stage) {
		// First it moves to the laptop's own account, and then, when that is spent, to the other box.
		mac, _, _ := s.macAndTwo(disliked("m1"), liked("b1"), disliked("c1"))
		for i, own := range []float64{60, 100} {
			s.set("m1", func(a *Account) { a.Week = own })
			mac.settle()
			c := mac.chat(fmt.Sprintf("s%d", i), opus)
			c.turn()
			s.set("b1", func(a *Account) {
				a.Next = []Answer{{Slow: 20 * time.Second, Wall: "5h"}}
				a.Five, a.FiveRolls = 100, time.Now().Add(10*time.Minute)
			})
			s.say("a turn is on its way to b1, whose five hours are used up, and while it is there the daemon is replaced")
			s.quietly(func() {
				done := make(chan bool)
				go func() { c.turn(); close(done) }()
				time.Sleep(5 * time.Second)
				mac.deploy()
				mac.chat(fmt.Sprintf("other-%d", i), opus).turn() // the new worker has read where the chats live
				<-done
			})
			s.say("the leaving worker moved the chat to %s. Ten minutes later b1 has room again", c.was)
			time.Sleep(12 * time.Minute)
			again := mac.chat(c.name, opus) // on a new connection, which the new worker serves
			again.was, again.last = c.was, c.last
			again.turn()
		}
	}},
	{"a-box-whose-yes-does-not-come-back", virtual, func(s *Stage) {
		// The front asks a box before it sends it a turn of a new chat. The box says yes, and waits for the turn.
		one, two := s.lab.boxes([]*Account{liked("b1")}, []*Account{disliked("c1")})
		rented := s.lab.rented("rented", one, two)
		rented.chat("s0", opus).turn()
		for _, box := range []string{"one", "two"} {
			s.lab.net.crawls(rented.id, box, time.Hour)
		}
		s.say("what the rented machine sends still arrives, and nothing comes back. Half a minute later the connections break")
		time.AfterFunc(30*time.Second, func() {
			s.lab.lose(rented, "one", false)
			s.lab.lose(rented, "two", false)
		})
		rented.chat("s1", opus).turn()
	}},
	{"a-chat-says-where-it-is-and-why", virtual, func(s *Stage) {
		mac, one, _ := s.macAndTwo(disliked("m1"), liked("b1"), &Account{Name: "c1", Week: 40, WeekRolls: hours(60)})
		c := mac.chat("5f3c1a20-0000-4000-8000-000000000001", opus)
		asked := func(m *Machine) {
			s.say("$ sr status 5f3c1a20, on %s\n    %s", m.name, strings.ReplaceAll(m.says("status", "5f3c1a20"), "\n", "\n    "))
		}
		turn := func() {
			time.Sleep(2 * time.Minute)
			c.turn()
			asked(mac)
		}
		turn()
		s.set("b1", func(a *Account) { a.Week = 100 })
		s.say("b1 has used up its week")
		turn()
		s.quietly(func() { time.Sleep(2 * time.Hour) })
		s.say("two quiet hours later")
		asked(mac)
		s.set("b1", func(a *Account) { a.Week, a.WeekRolls = 10, hours(36) })
		s.quietly(func() { time.Sleep(3 * time.Hour) })
		s.say("b1 has a new week, and three hours have gone by")
		turn()
		asked(one) // which does not know the laptop
		s.say("$ sr status --json 5f3c1a20\n    %s", mac.says("status", "--json", "5f3c1a20"))
	}},
	{"somebody-puts-an-account-first", virtual, func(s *Stage) {
		mac, one, two := s.lab.machine("mac", "SUBROUTER_CLIENT_NAME=laptop"), s.lab.machine("one").box(), s.lab.machine("two", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()
		for i, m := range []*Machine{mac, one, two} {
			m.up()
			m.hold([]*Account{disliked("m1"), liked("b1"), disliked("c1")}[i])
		}
		mac.knows(one, two)
		first := func(m *Machine, args ...string) {
			said, err := m.tries(append([]string{"claude", "first"}, args...)...)
			if err != nil {
				said += "\n" + err.Error()
			}
			s.say("$ sr %s, on %s\n    %s", strings.Join(append([]string{"claude", "first"}, args...), " "), m.name, strings.ReplaceAll(strings.TrimSpace(said), "\n", "\n    "))
		}
		chats := 0
		turn := func() *Chat {
			time.Sleep(2 * time.Minute)
			chats++
			c := mac.chat(fmt.Sprintf("s%d", chats), opus)
			c.turn()
			return c
		}
		stays := turn()
		first(mac, "c1", "--until", "3h")
		mac.servedBy(true, false, two)
		s.say("now also a server that the laptop may command")
		first(mac, "c1", "--until", "3h")
		turn()
		s.say("the chat that was there before")
		stays.turn()
		first(mac)
		s.lab.off(two, 20*time.Minute)
		s.say("the box of the first account is silent for twenty minutes")
		time.Sleep(3 * time.Minute)
		turn()
		first(mac, "c1", "--until", "5h")
		s.quietly(func() { time.Sleep(20 * time.Minute) })
		s.say("it is back")
		turn()
		s.set("c1", func(a *Account) { a.Five, a.FiveRolls = 100, hours(1) })
		s.quietly(func() { time.Sleep(10 * time.Minute) })
		s.say("c1 has used up its five hours")
		turn()
		first(mac, "c1", "--until", "4h")
		s.quietly(func() { time.Sleep(2 * time.Hour) })
		s.say("they are full again")
		turn()
		s.quietly(func() { time.Sleep(150 * time.Minute) })
		s.say("and the four hours are over")
		turn()
		first(mac)
	}},
	{"a-chat-that-moved-on-from-another-machine", virtual, func(s *Stage) {
		names := []string{"one", "two", "three"}
		var boxes []*Machine
		for i, name := range names {
			others := strings.Join(append(append([]string{}, names[:i]...), names[i+1:]...), ",")
			b := s.lab.machine(name, "SUBROUTER_SHARED_CLIENTS="+others).box()
			b.up()
			b.hold([]*Account{liked("b1"), {Name: "c1", Week: 80, WeekRolls: hours(160)}, {Name: "d1", Week: 40, WeekRolls: hours(40)}}[i])
			boxes = append(boxes, b)
		}
		for i, b := range boxes {
			b.knows(append(append([]*Machine{}, boxes[:i]...), boxes[i+1:]...)...)
		}
		here, there := s.lab.rented("here", boxes...).chat("s1", opus), s.lab.rented("there", boxes...).chat("s1", opus)
		here.turn()
		s.set("b1", func(a *Account) { a.Five, a.FiveRolls = 100, hours(4) })
		s.say("b1 has used up its five hours, and the chat goes on from another rented machine")
		there.turn()
		s.say("then from the first one again")
		here.was, here.last = there.was, there.last
		here.turn()
		there.was, there.last = here.was, here.last
		there.turn()
	}},
	{"a-chat-goes-on-elsewhere-while-its-box-is-silent", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{liked("b1")}, []*Account{disliked("c1")})
		here, there := s.lab.rented("here", one, two), s.lab.rented("there", one, two)
		stranger, known := here.chat("s1", opus), here.chat("s2", opus)
		moves := func(c *Chat, to *Machine) { c.from, c.client, c.dial = to, to.client(), to.dial }
		stranger.turn()
		moves(known, there)
		known.turn()
		moves(known, here)
		known.turn()
		s.lab.off(one, 6*time.Minute)
		s.say("the box of both chats is silent for six minutes, and somebody goes on with them on the other rented machine. That one has had the second chat before, and has never heard of the first one")
		for _, c := range []*Chat{stranger, known} {
			moves(c, there)
			c.until(5*time.Second, 60)
		}
	}},
	{"a-box-is-gone-for-a-rented-machine", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{liked("b1")}, []*Account{disliked("c1")})
		c := s.lab.rented("rented", one, two).chat("s1", opus)
		c.turn()
		s.lab.off(one, 10*time.Hour)
		began := time.Now()
		s.say("box one says nothing any more, and nobody else works on the rented machine")
		s.quietly(func() { c.until(20*time.Second, 90) })
		s.say("about %d minutes later the chat went on with %s", 10*int(time.Since(began).Minutes()/10+0.5), c.was)
	}},
	{"a-rented-machine-is-updated-while-a-turn-waits", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{liked("b1")}, []*Account{disliked("c1")})
		rented := s.lab.rented("rented", one, two)
		c := rented.chat("s1", opus)
		c.turn()
		s.lab.refuses(one, 4*time.Minute)
		s.say("box one refuses connections for four minutes. A minute later the relay is restarted, and a turn is waiting in it")
		var told time.Duration
		s.quietly(func() {
			done := make(chan bool)
			left := time.Now().Add(time.Minute)
			go func() {
				a := c.turn()
				told = time.Since(left)
				s.tape.mute(false)
				s.say("the turn: %s", a.said())
				s.tape.mute(true)
				close(done)
			}()
			time.Sleep(time.Minute)
			rented.restart()
			<-done
		})
		if s.say("it is told within a quarter of a minute: %v", told < 15*time.Second); told >= 15*time.Second {
			s.judge.broke(updateWithoutAGap, "a turn that was waiting in the relay heard %v later that the relay was leaving", told.Round(time.Second))
		}
		s.quietly(func() { c.until(5*time.Second, 90) })
		s.say("it went on with %s", c.was)
	}},
	{"a-box-forgets-the-tokens-for-a-moment", virtual, func(s *Stage) {
		mac, box := s.macAndBox([]*Account{disliked("m1"), {Name: "x1", Codex: true, Week: 100}}, []*Account{liked("b1"), {Name: "c1", Codex: true, Week: 40}})
		c, x := mac.chat("s1", opus), mac.chat("s2", gpt)
		c.turn()
		x.SocketTurn()
		for _, once := range []string{"", "1"} {
			box.forgetsTokens(33 * time.Second)
			time.Sleep(3 * time.Second)
			s.say("the box does not know the laptop's token for half a minute. The client asks for no second try: %v", once != "")
			req := must1(http.NewRequest("POST", "http://"+door+"/v1/messages", strings.NewReader(body(opus, "s1", "hello"))))
			req.Header.Set("X-Subrouter-Agent", "claude")
			req.Header.Set("X-Subrouter-Session", "s1")
			req.Header.Set("X-Subrouter-No-Retry", once)
			r := must1(mac.client().Do(req))
			_ = r.Body.Close()
			if s.say("it reads a 401, and signs in to something else: %v", r.StatusCode == 401); r.StatusCode == 401 {
				s.judge.broke(pooledLikePlain, "the box's 401 for the laptop went to an agent as its own")
			}
			time.Sleep(time.Minute)
		}
		c.turn()
	}},
	{"every-connection-to-the-box-is-dead", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		c := mac.chat("s0", opus)
		c.turn()
		s.quietly(func() {
			var all sync.WaitGroup
			for i := range 8 {
				all.Go(func() { mac.chat(fmt.Sprintf("s%d", i+1), opus).turn() })
			}
			all.Wait()
		})
		time.Sleep(20 * time.Second)
		s.lab.lose(mac, "box", true)
		s.say("the laptop was carried to another network. Its connections to the box are dead, and the box is fine")
		a := c.turn()
		if s.say("answered within a quarter of a minute: %v", a.Took < 15*time.Second); a.Code != 200 || a.Took >= 40*time.Second {
			s.judge.broke(silentBox, "%s after %v, though the box was there all the time", a.said(), a.Took.Round(time.Second))
		}
	}},
	{"a-client-names-somebody-elses-account", virtual, func(s *Stage) {
		one, two := s.lab.boxes([]*Account{disliked("b1")}, []*Account{liked("c1")})
		guest := s.lab.machine("guest")
		token := one.token("a-guest", "membership")
		client := &http.Client{Transport: &http.Transport{DialContext: guest.dial, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		_ = two
		ask := func(name string) string {
			req := must1(http.NewRequest("POST", one.address()+"/v1/messages", strings.NewReader(body(opus, "guest", "hello"))))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Subrouter-Agent", "claude")
			if name != "" {
				req.Header.Set("X-Subrouter-Account-ID", name)
			}
			r := must1(client.Do(req))
			defer r.Body.Close()
			said := string(must1(io.ReadAll(r.Body)))
			for _, account := range []string{"b1", "c1"} {
				if name != "" && (name == account && strings.Contains(said, "no account") || strings.Contains(fmt.Sprint(r.Header), account)) {
					s.judge.broke(nothingInternalLeaks, "a client's token named %s, and learned of %s: %d %v %.120q", name, account, r.StatusCode, shows(r.Header, account), said)
				}
			}
			return fmt.Sprintf("%d, %d headers of the pool", r.StatusCode, strings.Count(strings.ToLower(fmt.Sprint(r.Header)), "x-subrouter"))
		}
		s.say("somebody with a client's token asks box one, for no account by name: %s", ask(""))
		for _, name := range []string{"b1", "c1", "nobody"} {
			s.say("for %s: %s", name, ask(name))
		}
	}},
	{"who-may-call-a-box", virtual, func(s *Stage) {
		// A stranger comes to the public door of a box, and to the port at which its own programs ask.
		one, _ := s.lab.boxes([]*Account{liked("b1")}, []*Account{disliked("c1")})
		stranger := s.lab.machine("stranger")
		public := &http.Client{Transport: &http.Transport{DialContext: stranger.dial, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		ask := func(c *http.Client, method, url, token string) (int, string) {
			req := must1(http.NewRequest(method, url, strings.NewReader(map[string]string{"GET": "", "POST": body(opus, "", "hello")}[method])))
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			r, err := c.Do(req)
			if err != nil {
				return 0, ""
			}
			defer r.Body.Close()
			return r.StatusCode, string(must1(io.ReadAll(r.Body)))
		}
		everybody, turns, accounts := []string{"/_subrouter/health", "/_subrouter/ready"}, []string{"/v1/messages", "/"}, []string{"/_subrouter/usage-status"} // the root is the health page once more
		for _, who := range []struct {
			words, token string
			may          []string
		}{{"no token", "", everybody}, {"a token that nobody gave out", "srk_" + strings.Repeat("0f", 32), everybody},
			{"a client's token", one.token("a-guest", "membership"), slices.Concat(everybody, turns)}, {"another machine's token", one.token("a-peer", "peer"), slices.Concat(everybody, turns, accounts)}} {
			var said []string
			for _, what := range []string{"GET /_subrouter/health", "GET /_subrouter/ready", "POST /v1/messages", "GET /_subrouter/usage-status", "GET /_subrouter/accounts", "GET /_subrouter/sessions", "GET /_subrouter/pool",
				"GET /_subrouter/pool.json", "GET /", "POST /_subrouter/account-import", "POST /_subrouter/first", "POST /_subrouter/drain", "GET /_subrouter/nothing"} {
				method, path, _ := strings.Cut(what, " ")
				code, got := ask(public, method, one.address()+path, who.token)
				said = append(said, fmt.Sprintf("%s %d", path, code))
				if code < 400 && !slices.Contains(who.may, path) || strings.Contains(got, `"b1"`) && !slices.Contains(who.may, accounts[0]) {
					s.judge.broke(noTokenNoService, "with %s %s gets %d and %.100q at the public door of a box", who.words, what, code, got)
				}
			}
			s.say("with %s: %s", who.words, strings.Join(said, ", "))
		}
		code, _ := ask(&http.Client{Transport: &http.Transport{DialContext: stranger.dial}}, "GET", "http://"+one.ip+strings.TrimPrefix(door, "127.0.0.1")+"/_subrouter/accounts", adminToken)
		if s.say("at the port for its own programs somebody from elsewhere gets no connection: %v", code == 0); code != 0 {
			s.judge.broke(noTokenNoService, "the port for a box's own programs answers another machine with %d", code)
		}
	}},
	{"a-token-count-while-the-box-is-away", virtual, func(s *Stage) {
		mac, one, _ := s.macAndTwo(disliked("m1"), liked("b1"), disliked("c1"))
		c := mac.chat("s1", opus)
		c.turn()
		s.lab.refuses(one, 70*time.Second)
		s.say("its box refuses connections for 70 seconds, and Claude Code counts the tokens of the chat")
		c.ask("POST", "/v1/messages/count_tokens", "X-Subrouter-Session", "s1", "X-Subrouter-Agent", "claude")
		time.Sleep(3 * time.Second)
		c.turn()
	}},
	{"the-laptops-network-refuses-for-twenty-minutes", virtual, func(s *Stage) {
		mac, _, _ := s.macAndTwo(disliked("m1"), liked("b1"), disliked("c1"))
		c := mac.chat("s1", opus)
		c.turn()
		s.lab.lose(mac, "", false)
		s.lab.closed(Trouble{From: mac.id, To: "provider", Err: syscall.ECONNREFUSED}, 20*time.Minute)
		s.lab.closed(Trouble{From: mac.id, To: "two", Err: syscall.ECONNREFUSED}, 20*time.Minute)
		s.lab.closed(Trouble{From: mac.id, To: "one", Err: syscall.ECONNREFUSED}, 20*time.Minute+25*time.Second)
		s.say("the building's gateway refuses every new connection for 20 minutes. The way to the chat's box opens 25 seconds after the others")
		s.quietly(func() {
			go mac.chat("s2", opus).until(7*time.Second, 200)
			c.until(5*time.Second, 200)
		})
		s.say("the chat went on with %s", c.was)
	}},
	{"many-leave-while-they-wait", virtual, func(s *Stage) {
		mac, box := s.macAndBox([]*Account{disliked("m1")}, []*Account{liked("b1")})
		c := mac.chat("s0", opus)
		c.turn()
		var all []*Chat
		s.quietly(func() {
			for i := range 30 {
				n := mac.chat(fmt.Sprintf("s%d", i+1), opus)
				n.turn()
				all = append(all, n)
			}
			s.lab.refuses(box, 9*time.Minute)
			for range 24 {
				var left sync.WaitGroup
				for _, n := range all {
					left.Go(func() {
						ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
						defer stop()
						n.Turn(ctx)
					})
				}
				left.Wait()
			}
		})
		time.Sleep(5 * time.Minute)
		s.say("the box was away for nine minutes, and some 380 turns were given up while they waited. It is back, and then away again for 20 seconds")
		s.lab.refuses(box, 20*time.Second)
		c.turn()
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
