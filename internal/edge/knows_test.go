//go:build edge

package edge

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

func init() { scenarios = append(scenarios, knows...) }

// starts has the machine begin three chats one after the other, and is the accounts that they went to and how many turns were
// refused by a provider on the way.
func (s *Stage) starts(m *Machine, name string) string {
	s.mu.Lock()
	before := len(s.calls)
	s.mu.Unlock()
	by := []string{}
	s.quietly(func() {
		for i := range 3 {
			went := m.chat(fmt.Sprintf("%s-%d", name, i), opus).turn().By
			if went == "" {
				went = "nobody"
			}
			by = append(by, strings.Split(went, "-")[0])
		}
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	refused := 0
	for _, c := range s.calls[before:] {
		if c.Turn != "" && c.Kind != "begun" {
			refused++
		}
	}
	return fmt.Sprintf("three new chats go to %s, after %d refusals", strings.Join(by, ", "), refused)
}

// What a daemon knows of its accounts, in situations in which the providers' last word is old, or comes from somebody else.
var knows = []Scenario{
	{"what-lies-on-another-day-than-the-week", long, func(s *Stage) {
		in := func(minutes float64) time.Time { return time.Now().Add(time.Duration(minutes * float64(time.Minute))) }
		spent := func(a *Account) { a.Fable = 100 }
		unread := func(a *Account) { a.Fable, a.NoUsage = 100, true }
		s.lessons([]lesson{
			{words: "Fable is used up and rolls after 47 minutes, days before the week", first: Account{WeekRolls: in(7000), FableRolls: in(47)}, hits: spent, models: []string{fable, opus}},
			{words: "the same, and nobody may read the usage page", first: Account{WeekRolls: in(7000), FableRolls: in(47)}, hits: unread, models: []string{fable, opus}},
			{words: "the same, and the daemon is restarted after ten minutes", first: Account{WeekRolls: in(7000), FableRolls: in(47)}, hits: unread, models: []string{fable, opus}, after: map[int]string{10: "restart"}},
			{words: "the same, on a box", box: true, first: Account{WeekRolls: in(7000), FableRolls: in(47)}, hits: unread, models: []string{fable, opus}},
			{words: "the week rolls after 47 minutes, and Fable is used up for days after that", first: Account{Week: 80, WeekRolls: in(47), FableRolls: in(4000)}, hits: spent, models: []string{fable, opus}},
			{words: "the week is used up, and the five hours roll after 22 minutes", first: Account{Five: 60, FiveRolls: in(22), WeekRolls: in(67)}, hits: func(a *Account) { a.Week = 100 }, single: true},
			{words: "Codex: thirty days are used up, and roll after 47 minutes", first: Account{Codex: true, Meters: byMonth, WeekRolls: in(47)}, hits: func(a *Account) { a.Week = 100 }, single: true},
			{words: "Codex on its socket: the workspace of a seat that is billed by use has reached its limit", socket: true, first: Account{Codex: true, Meters: byUse, WeekRolls: in(20000)}, hits: func(a *Account) { a.Week = 100 }},
			{words: "Codex: the workspace of a plan has spent its money, and the plan's own limits read well", first: Account{Codex: true}, hits: func(a *Account) { a.WorkspaceFull = true }},
			{words: "Codex on its socket: the same", socket: true, first: Account{Codex: true}, hits: func(a *Account) { a.WorkspaceFull = true }},
			{words: "Codex on its socket: the plan has not the model", socket: true, first: Account{Codex: true}, hits: func(a *Account) { a.Lacks = gpt }},
			{words: "Codex on its socket: a seat that is billed by use has reached its limit, and the usage page does not show it for two hours", socket: true, first: Account{Codex: true, Meters: byUse, WeekRolls: in(20000)}, hits: func(a *Account) { a.old(2 * time.Hour); a.Week = 100 }},
		})
	}},
	{"a-login-is-barred-and-can-be-renewed", virtual, func(s *Stage) {
		barred, turns := func(a *Account) { a.Barred = true }, func(a *Account) { a.BarredTurns = true }
		s.lessons([]lesson{
			{words: "Anthropic lets nobody in with a login, and renews it all the same", hits: barred},
			{words: "the same, and somebody signs in again after half an hour, in vain", hits: barred, after: map[int]string{30: "sign in"}},
			// The daemon asks nothing of a barred account, so it stays out until he does something himself (2026-12-29).
			{words: "the same, and Anthropic lets him in again after half an hour, and nobody does anything", hits: barred, after: map[int]string{30: "let in"}},
			{words: "that, and he signs in again after an hour", hits: barred, after: map[int]string{30: "let in", 60: "sign in"}},
			{words: "that, and he pins one turn to it after an hour", hits: barred, after: map[int]string{30: "let in", 60: "pin"}},
			{words: "the same, and the daemon is restarted after ten minutes", hits: barred, after: map[int]string{10: "restart"}},
			{words: "the same, and the login is renewed every twelve minutes", first: Account{LoginFor: 12 * time.Minute}, hits: barred},
			{words: "the same, on a box", box: true, hits: barred, after: map[int]string{30: "let in"}},
			{words: "Anthropic refuses the turns of a login alone, and its usage page reads well", hits: turns},
			{words: "the same, and the login is renewed every twelve minutes", first: Account{LoginFor: 12 * time.Minute}, hits: turns},
			{words: "the same, and the daemon is restarted too", first: Account{LoginFor: 12 * time.Minute}, hits: turns, after: map[int]string{40: "restart"}},
		})
	}},
	{"a-box-has-room-again-while-the-laptop-is-quiet", virtual, func(s *Stage) {
		// Nobody else has room. The laptop heard that the box's account was used up, and asks nobody until somebody types again.
		for n, c := range []struct {
			words string
			full  func(*Account)
			back  func(*Machine, *Account)
		}{
			{"its five hours roll", func(a *Account) { a.Five, a.FiveRolls = 100, time.Now().Add(6*time.Minute) }, nil},
			{"its week rolls", func(a *Account) { a.Week, a.WeekRolls = 100, time.Now().Add(6*time.Minute) }, nil},
			{"somebody uses a reset of it on the box", func(a *Account) { a.Week, a.Resets = 100, []*Reset{reset("week_reset", 300)} }, func(box *Machine, a *Account) {
				s.set(a.Name, func(a *Account) { a.Fable = 100 }) // else the command refuses: he-asks-for-a-reset-after-a-refusal
				box.settle()
				box.says("claude", "reset", a.Name, "--yes")
			}},
			{"Anthropic gives it back early", func(a *Account) { a.Week = 100 }, func(box *Machine, a *Account) { s.set(a.Name, func(a *Account) { a.Week = 0 }); box.settle() }},
			{"somebody adds another account to the box", func(a *Account) { a.Week = 100 }, func(box *Machine, a *Account) { box.hold(liked("new-" + a.Name)) }},
		} {
			for _, quiet := range []time.Duration{3 * time.Minute, 9 * time.Minute, 40 * time.Minute} {
				name := func(a string) string { return fmt.Sprintf("%s-%d-%d", a, n, int(quiet.Minutes())) }
				mac, box := s.lab.machine(name("mac")), s.lab.machine(name("box"), "SUBROUTER_AUTO_RESET=0").box()
				mac.up()
				box.up()
				mac.hold(&Account{Name: name("m1"), Week: 100, WeekRolls: hours(90)})
				b1 := liked(name("b1"))
				box.hold(b1)
				mac.knows(box)
				chat := mac.chat(name("s"), opus)
				var a Answered
				tries := 0
				s.quietly(func() {
					chat.turn()
					s.set(b1.Name, c.full)
					chat.turn()
					time.Sleep(6*time.Minute + time.Second)
					if c.back != nil {
						s.World.byHand = true
						c.back(box, b1)
						s.World.byHand = false
					}
					time.Sleep(quiet)
					for tries < 5 && a.Code != 200 {
						a = chat.turn()
						tries++
						time.Sleep(20 * time.Second)
					}
				})
				s.say("%s, and the laptop is quiet for %d minutes after that: answered at try %d by %s, within half a minute: %v", c.words, int(quiet.Minutes()), tries, strings.Split(a.By, "-")[0], a.Took < 30*time.Second)
				mac.leaves()
				box.leaves()
			}
		}
	}},
	{"a-chats-account-has-room-again-while-the-laptop-is-quiet", virtual, func(s *Stage) {
		// Others use up the five hours of the chat's account on a box, and the laptop hears of it. Then nobody types for a while,
		// and the hours roll. The chat's cache is warm there, and the laptop's own account has room.
		for n, quiet := range []time.Duration{3 * time.Minute, 6 * time.Minute, 12 * time.Minute, 30 * time.Minute} {
			name := func(a string) string { return fmt.Sprintf("%s-%d", a, n) }
			mac, box := s.lab.machine(name("mac")), s.lab.machine(name("box")).box()
			mac.up()
			box.up()
			mac.hold(disliked(name("m1")))
			box.hold(liked(name("b1")))
			mac.knows(box)
			c := mac.chat(name("s"), opus)
			s.quietly(func() {
				c.turn()
				s.set(name("b1"), func(a *Account) { a.Five, a.FiveRolls = 100, time.Now().Add(3*time.Minute) })
				box.settle()
				time.Sleep(time.Minute)
				mac.call("GET", "/_subrouter/peers/usage-status", nil) // somebody looks at the laptop
				mac.chat(name("other"), opus).turn()
				time.Sleep(2*time.Minute + quiet)
				c.turn()
			})
			s.say("the five hours of b1 rolled %d minutes ago, and nobody typed since: the chat that lives there goes on on %s", int(quiet.Minutes()), strings.Split(c.was, "-")[0])
			mac.leaves()
			box.leaves()
		}
	}},
	{"how-often-a-page-that-refuses-is-asked", virtual, func(s *Stage) {
		// Whoever asks again and again is refused for longer. Nobody sees these questions, so they are counted here.
		n := 0
		for _, codex := range []bool{false, true} {
			for _, c := range []struct {
				words              string
				looks, works, anew bool
			}{{"nobody looks or works", false, false, false}, {"somebody looks every minute", true, false, false}, {"a chat works", false, true, false}, {"nobody looks or works, and the daemon has just started", false, false, true}, {"a chat works, and the daemon has just started", false, true, true}} {
				m := s.lab.machine(fmt.Sprintf("m%d", n))
				m.up()
				a, b := &Account{Name: fmt.Sprintf("a%d", n), Codex: codex, Week: 30}, &Account{Name: fmt.Sprintf("b%d", n), Codex: codex, Week: 40}
				m.hold(a, b)
				if c.looks {
					s.watch(m)
				}
				time.Sleep(10 * time.Minute)
				s.set(a.Name, func(a *Account) { a.NoUsage = true })
				time.Sleep(time.Minute)
				if c.anew {
					m.restart()
				}
				s.mu.Lock()
				before := a.asked
				s.mu.Unlock()
				s.quietly(func() {
					chat := m.chat(fmt.Sprintf("s%d", n), map[bool]string{false: opus, true: gpt}[codex])
					for began := time.Now(); time.Since(began) < time.Hour; time.Sleep(time.Minute) {
						if c.works {
							chat.turn()
						}
					}
				})
				s.mu.Lock()
				asked := a.asked - before
				s.mu.Unlock()
				about := "under nine times" // no number is near these limits: with chance alone it is 6 or 7, 11 or 12, and 59 to 61
				for _, times := range []int{9, 40, 200} {
					if asked >= times {
						about = fmt.Sprintf("over %d times", times)
					}
				}
				s.say("%s refuses to show the limits of an account for an hour, and %s: it is asked %s", map[bool]string{false: "Anthropic", true: "OpenAI"}[codex], c.words, about)
				m.leaves()
				n++
			}
		}
	}},
	{"what-a-daemon-knows-when-it-starts", virtual, func(s *Stage) {
		// Nobody may read the usage page from some time before the start until long after it, so the daemon goes by what it wrote
		// down. The first account is the one that chats go to, and the second one that they go to when they must.
		for n, c := range []struct {
			words string
			hits  func(*Account)
			quiet time.Duration
		}{
			{"the first has room", func(*Account) {}, 0},
			{"the first is used up for a day", func(a *Account) { a.Week = 100 }, 0},
			{"the five hours of the first are used up", func(a *Account) { a.Five, a.FiveRolls = 100, time.Now().Add(30*time.Minute) }, 0},
			{"the first refuses a turn and says to wait for eight minutes", func(a *Account) { a.Next = []Answer{{Shed: true, Wait: 8 * time.Minute}} }, 0},
			{"the login of the first has ended", func(a *Account) { a.Dead = true }, 0},
		} {
			for i, how := range []string{"restarted", "updated"} {
				for _, after := range []time.Duration{4 * time.Minute, 90 * time.Minute}[i:] {
					name := func(a string) string { return fmt.Sprintf("%s-%d-%d-%s", a, n, int(after.Minutes()), how) }
					m := s.lab.machine(name("m"))
					m.up()
					first, second := liked(name("first")), disliked(name("second"))
					m.hold(first, second)
					s.quietly(func() {
						m.chat(name("s"), opus).turn()
						s.set(first.Name, c.hits)
						m.chat(name("t"), opus).turn()
						m.settle()
						for _, a := range []*Account{first, second} {
							s.set(a.Name, func(a *Account) { a.NoUsage = true })
						}
						time.Sleep(after)
						if how == "restarted" {
							m.restart()
						} else {
							m.deploy()
						}
						time.Sleep(5 * time.Second)
					})
					s.say("%s, and the daemon is %s %d minutes after its last reading: %s", c.words, how, int(after.Minutes()), s.starts(m, name("n")))
					m.leaves()
				}
			}
		}
	}},
	{"a-new-login-while-the-usage-page-holds-off-the-old-one", virtual, func(s *Stage) {
		// Anthropic holds off whoever asks, by his login. A new login may ask at once.
		for n, ended := range []bool{false, true} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			a, b := liked(fmt.Sprintf("a%d", n)), disliked(fmt.Sprintf("b%d", n))
			m.hold(a, b)
			s.watch(m)
			time.Sleep(3 * time.Minute)
			s.set(a.Name, func(a *Account) {
				a.SaysWhen, a.Refused = true, []span{{time.Now(), time.Now().Add(3 * time.Hour)}}
				a.Dead = ended
			})
			time.Sleep(20 * time.Minute)
			s.set(a.Name, func(a *Account) { a.signIn(time.Now()); a.Refused, a.Week = nil, 85 })
			m.call("POST", "/_subrouter/account-import", a.imported())
			minutes := 0
			for ; minutes < 60; minutes++ {
				if row := m.row(m.page(), a); row != nil && len(row.Windows) > 1 && row.Windows[1].UsedPercent > 80 {
					break
				}
				time.Sleep(time.Minute)
			}
			s.say("the old login had ended: %v. Somebody signs in again, and the page shows what is used now after %d minutes. Then %s", ended, minutes, s.starts(m, fmt.Sprintf("m%d-n", n)))
			m.leaves()
		}
	}},
	{"he-asks-for-a-reset-after-a-refusal", virtual, func(s *Stage) {
		// He asks because a chat has just met the limit. The daemon has that refusal in its books beside the figures that it read.
		s.World.byHand = true
		for n, c := range []struct {
			words        string
			codex, boxed bool
			fable        bool // the limit and the reset are Fable's
			unread       bool // and nobody may read the usage page since
		}{{"Claude", false, false, false, false}, {"Claude, on a box, and he asks at his laptop", false, true, false, false}, {"Claude, and it is Fable's", false, false, true, false},
			{"Claude, and nobody may read the usage page since", false, false, false, true}, {"Codex", true, false, false, false}} {
			mac := s.lab.machine(fmt.Sprintf("m%d", n), "SUBROUTER_AUTO_RESET=0")
			mac.up()
			holds := mac
			if c.boxed {
				holds = s.lab.machine(fmt.Sprintf("box%d", n), "SUBROUTER_AUTO_RESET=0", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()
				holds.up()
			}
			a := &Account{Name: fmt.Sprintf("a%d", n), Codex: c.codex, Week: 40, Fable: 20, WeekRolls: hours(90), Resets: []*Reset{reset("week_reset", 300)}}
			a.Resets[0].Fable = c.fable
			holds.hold(a)
			if c.boxed {
				mac.servedBy(true, false, holds)
				mac.knows(holds)
			}
			s.watch(holds)
			model, command := opus, []string{"claude", "reset", a.Name, "--yes"}
			switch {
			case c.codex:
				model, command = gpt, []string{"codex", "reset", a.Name + "@example.com", "--yes"}
			case c.fable:
				model = fable
			}
			chat := mac.chat(fmt.Sprintf("s%d", n), model)
			tries, said := 0, ""
			s.quietly(func() {
				chat.turn()
				s.set(a.Name, func(a *Account) {
					if a.NoUsage = c.unread; c.fable {
						a.Fable = 100
					} else {
						a.Week = 100
					}
				})
				chat.turn()
				for ; tries < 4 && len(a.Resets[0].Claimed) == 0; tries++ {
					time.Sleep(time.Duration(tries*tries) * time.Minute)
					said = must2(mac.tries(command...))
				}
			})
			used := len(a.Resets[0].Claimed)
			if used == 0 && !c.unread {
				s.judge.broke(resetOnceNeverLapses, "%s: %s is used up and holds a reset, and nobody can use it by hand: %s", c.words, a.Name, said)
			}
			lines := strings.Split(strings.TrimSpace(said), "\n")
			s.say("%s: asked %d times, used %d times. The last answer: %s", c.words, tries, used, lines[len(lines)-1])
			mac.leaves()
			if c.boxed {
				holds.leaves()
			}
		}
	}},
	{"he-asks-again-when-the-account-was-not-as-he-saw-it", virtual, func(s *Stage) {
		// He saw two resets, and one was used in Claude itself just before he asked. So he is turned down with good reason: by the
		// daemon, which reads the account anew, or by Anthropic, when the daemon has just read it. Then he means the one that is left.
		s.World.byHand = true
		n := 0
		for _, old := range []bool{true, false} {
			for _, unread := range []bool{false, true} {
				m := s.lab.machine(fmt.Sprintf("m%d", n), "SUBROUTER_AUTO_RESET=0")
				m.up()
				a := &Account{Name: fmt.Sprintf("a%d", n), Week: 100, Fable: 100, WeekRolls: hours(90), Resets: []*Reset{reset("week_reset_0", 300), reset("week_reset_1", 400)}}
				m.hold(a)
				m.settle()
				if old {
					time.Sleep(3 * time.Minute)
				}
				s.set(a.Name, func(a *Account) { a.Resets[0].Claimed = []time.Time{time.Now()} })
				ask := func() string {
					said := strings.Split(must2(m.tries("claude", "reset", a.Name, "--yes")), "\n")
					return said[len(said)-1]
				}
				s.say("the daemon has just read the account: %v. He asks: %s", !old, ask())
				s.set(a.Name, func(a *Account) { a.NoUsage = unread })
				said, tries := "", 0
				for _, minutes := range []int{1, 5, 20} {
					time.Sleep(time.Duration(minutes) * time.Minute)
					tries++
					if said = ask(); len(a.Resets[1].Claimed) > 0 {
						break
					}
				}
				if len(a.Resets[1].Claimed) == 0 {
					s.judge.broke(resetOnceNeverLapses, "%s is used up and holds a reset, and nobody can use it by hand since he was turned down once: %s", a.Name, said)
				}
				s.say("    From then on the usage page refuses: %v. He asks again %d times, and the resets are used %s. The last answer: %s", unread, tries, a.used(), said)
				m.leaves()
				n++
			}
		}
	}},
	{"he-asks-again-after-the-daemons-own-claim-came-first", virtual, func(s *Stage) {
		// His command waits while the daemon uses a reset itself, and then the account is not as he saw it. An hour later the week is
		// used up again, nobody can read the usage page any more, and he asks for the one that is left.
		s.World.byHand = true
		for n, unread := range []bool{false, true} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			a := &Account{Name: fmt.Sprintf("a%d", n), Week: 99, WeekRolls: hours(100), NextClaims: []ClaimAnswer{{Slow: 10 * time.Second}}, Resets: []*Reset{reset("reset_0", 60), reset("reset_1", 80)}}
			m.hold(a)
			c := m.chat("s"+a.Name, opus)
			ask := func() string {
				said := strings.Split(must2(m.tries("claude", "reset", a.Name, "--yes")), "\n")
				return said[len(said)-1]
			}
			first, last, tries := "", "", 0
			s.quietly(func() {
				c.turn()
				s.set(a.Name, func(a *Account) { a.Week = 100 })
				go c.turn()
				time.Sleep(2 * time.Second)
				first = ask()
				s.set(a.Name, func(a *Account) { a.NoUsage = unread })
				time.Sleep(time.Hour)
				s.set(a.Name, func(a *Account) { a.Week, a.Fable = 100, 100 })
				for ; tries < 3 && len(a.Resets[1].Claimed) == 0; tries++ {
					last = ask()
					time.Sleep(5 * time.Minute)
				}
			})
			s.say("he asks while the daemon uses one itself: %s", first)
			if len(a.Resets[1].Claimed) == 0 {
				s.judge.broke(resetOnceNeverLapses, "%s is used up and holds a reset, and nobody can use it by hand since he was turned down once: %s", a.Name, last)
			}
			s.say("    From then on the usage page refuses: %v. He asks again %d times, and the resets are used %s. The last answer: %s", unread, tries, a.used(), last)
			m.leaves()
		}
	}},
	{"haiku-meets-the-five-hours-on-a-spent-week", virtual, func(s *Stage) {
		// The week is used up for days, and Haiku may go on (PATCHES 130), until it uses up the five hours. Those roll. That is no word
		// on the week: whoever asks for Opus is told when the week comes back.
		m := s.lab.machine("mac")
		m.up()
		a := &Account{Name: "a", Week: 100, WeekRolls: hours(70), Five: 40, FiveRolls: time.Now().Add(20 * time.Minute)}
		m.hold(a, &Account{Name: "b", Week: 100, WeekRolls: hours(120), Five: 40, FiveRolls: time.Now().Add(20 * time.Minute)})
		s.watch(m)
		c := m.chat("h", haiku)
		for part, when := range []string{"at first", "after Haiku has used up the five hours, and they have rolled,"} {
			s.quietly(func() {
				if part == 1 {
					for _, name := range []string{"a", "b"} {
						s.set(name, func(a *Account) { a.Five, a.FiveRolls = 100, time.Now().Add(10*time.Minute) })
					}
				}
				for range 3 {
					time.Sleep(6 * time.Minute)
					c.turn()
				}
				time.Sleep(4 * time.Minute)
			})
			until := "no time"
			for _, w := range m.row(m.page(), a).Windows {
				if w.UsedPercent == 100 {
					until = about(time.Until(w.At))
				}
			}
			s.say("%s the page calls a used up for another %s", when, until)
			m.chat(fmt.Sprintf("o%d", part), opus).turn()
		}
	}},
	{"haiku-is-refused-once-by-a-full-account", virtual, func(s *Stage) {
		// Found in world 10 of late-answers on 2026-12-29: what Haiku was refused held the large models there and not Haiku. So each
		// chat was lent out while the account paused, went to it again, was refused as well, and moved a second time.
		m := s.lab.machine("mac")
		m.up()
		m.hold(liked("a"), disliked("b"))
		first, second := m.chat("first", haiku), m.chat("second", haiku)
		first.turn()
		second.turn()
		s.set("a", func(a *Account) { a.Five = 100 })
		s.say("the five hours of a are used up")
		first.turn()
		time.Sleep(2 * time.Minute)
		s.say("two minutes later the other chat goes on, and nobody asks a again")
		second.turn()
	}},
	{"a-seat-that-costs-money-and-nobody-can-read-it", virtual, func(s *Stage) {
		for n, how := range []string{"goes on", "is restarted"} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			seat := &Account{Name: fmt.Sprintf("seat%d", n), Codex: true, Meters: byUse, Week: 10, WeekRolls: hours(400)}
			plans := []*Account{{Name: fmt.Sprintf("p%d", n), Codex: true, Week: 30, WeekRolls: hours(100)}, {Name: fmt.Sprintf("q%d", n), Codex: true, Week: 97, WeekRolls: hours(120)}}
			m.hold(append(plans, seat)...)
			for _, a := range append(plans, seat) {
				s.set(a.Name, func(a *Account) { a.NoUsage = true })
			}
			time.Sleep(40 * time.Minute)
			if how == "is restarted" {
				m.restart()
			}
			by := []string{}
			s.quietly(func() {
				for i := range 6 {
					by = append(by, m.chat(fmt.Sprintf("m%d-%d", n, i), gpt).turn().By[:1])
				}
			})
			s.say("for forty minutes nobody can read the limits of two plans and of a seat that is billed by use, and the daemon %s: six chats go to %s", how, strings.Join(by, " "))
			m.leaves()
		}
	}},
	{"the-last-hour-and-one-thing-more", long, func(s *Stage) {
		at := func(name string, codex bool, held ...*Reset) *Account {
			a := &Account{Name: name, Codex: codex, Week: 30, WeekRolls: hours(100), Resets: held}
			if codex {
				a.Week = 70
			}
			return a
		}
		fails := func(from, count int) func(*Machine) {
			return func(m *Machine) {
				time.Sleep(time.Duration(from) * time.Minute)
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.FailedLists = count })
			}
		}
		month := func(rolls float64) *Account {
			a := at("a", true, reset("credit", 4))
			a.Meters, a.WeekRolls = byMonth, hours(rolls)
			return a
		}
		first := at("a", true, reset("credit", 4))
		first.FailedLists = 1
		three := func() (all []*Account) {
			for _, name := range []string{"a", "b", "c"} {
				all = append(all, at(name, false, reset("week_reset", 4)))
			}
			return all
		}
		s.fates([]fate{
			{words: "Codex, and one question for its credits fails two hours before", uses: "1", hold: only(at("a", true, reset("credit", 4))), model: gpt, pace: 0.6, lasts: 5, meanwhile: fails(119, 1)},
			{words: "Codex, and the questions for its credits fail when the last hour begins", uses: "1", hold: only(at("a", true, reset("credit", 4))), model: gpt, pace: 0.6, lasts: 5, meanwhile: fails(175, 3)},
			{words: "Codex, and nobody works, and one question for its credits fails", uses: "1", hold: only(at("a", true, reset("credit", 4))), idle: true, alone: true, lasts: 5, meanwhile: fails(119, 1)},
			{words: "Codex, and the first question for its credits fails", uses: "1", hold: only(first), model: gpt, pace: 0.6, lasts: 5},
			{words: "Codex, and a credit comes after a question for the credits has failed", uses: "1", hold: only(at("a", true)), model: gpt, pace: 0.6, lasts: 5, meanwhile: func(m *Machine) {
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.FailedLists, a.Resets = 1, []*Reset{reset("credit", 3)} })
			}},
			{words: "Codex, and its long limit is one of thirty days, of which more is used than time has gone by", uses: "1", hold: only(month(300)), model: gpt, pace: 0.6, lasts: 5},
			{words: "the same, and less is used than time has gone by", uses: "0", why: "a credit on an account behind its pace is let go (PATCHES 142)", hold: only(month(100)), model: gpt, pace: 0.6, lasts: 5},
			{words: "three end together, and the first account is kept for pinned sessions", uses: "0 1 1", why: "such an account's resets are its owner's own (PATCHES 98)", hold: three(), env: []string{"SUBROUTER_PIN_ONLY_ACCOUNTS=a7"}, pace: 0.6, lasts: 5},
			{words: "three end together, and the login of the first has ended", uses: "0 1 1", hold: three(), pace: 0.6, lasts: 5, meanwhile: func(m *Machine) { m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Dead = true }) }},
			{words: "three end together, and nothing is used of the first", uses: "0 1 1", why: "a claim must add 1% (PATCHES 142)", hold: func() []*Account { all := three(); all[0].Week = 0; return all }(), idle: true, lasts: 5},
			{words: "it is for Fable, which rolls two hours after it ends and days before the week", uses: "1", hold: only(func() *Account {
				a := at("a", false, reset("fable_reset", 4))
				a.Fable, a.FableRolls, a.Resets[0].Fable = 60, hours(6), true
				return a
			}()), model: fable, pace: 0.6, lasts: 5},
			{words: "it is for Fable, which rolls half an hour before it ends, and nobody works", uses: "0", why: "the roll gives Fable back free", hold: only(func() *Account {
				a := at("a", false, reset("fable_reset", 4))
				a.Fable, a.FableRolls, a.Resets[0].Fable = 60, hours(3), true
				return a
			}()), idle: true, lasts: 5},
		})
	}},
}

// hears is a world in which a daemon can't go by the last reading alone. Its accounts are counted in every way that the providers
// have, their usage pages refuse, lag behind or leave something out for a while, limits come back early, logins are barred and
// renewed, and the laptop and its box are quiet for hours and start anew in between. Somebody looks at both.
func (l *Lab) hears(draw *rand.Rand) {
	l.putsOff = true
	mac, box := l.machine("mac"), l.machine("box").box()
	seconds := func(from, to int) time.Duration { return time.Duration(from+draw.IntN(to-from)) * time.Second }
	with := Mix{codex: true, titles: draw.IntN(3) == 0}
	var all []*Account
	credits := l.pastThePlans(mac)
	for i, m := range []*Machine{mac, box} {
		m.up()
		mine := append(l.claude(draw, []string{"m", "b"}[i], 2+draw.IntN(2)), l.codex(draw, []string{"mx", "bx"}[i], 1+draw.IntN(2))...)
		for _, a := range mine {
			switch what := draw.IntN(6); {
			case a.Codex && what < 3:
				a.Meters = []string{weekFirst, byMonth, byUse}[what]
				if a.Meters != weekFirst {
					a.WeekRolls = l.began.Add(time.Duration(2+draw.IntN(600)) * time.Hour)
				}
			case !a.Codex && what < 3:
				a.FableRolls = l.began.Add(time.Duration(2+draw.IntN(150)) * time.Hour)
			case !a.Codex && what == 3:
				a.Plan = []string{"max", "pro"}[draw.IntN(2)]
			}
			if draw.IntN(3) == 0 {
				a.LoginFor = time.Duration(65+draw.IntN(120)) * time.Minute
			}
		}
		credits(mine...)
		m.hold(mine...)
		all = append(all, mine...)
	}
	mac.knows(box)
	for _, m := range []*Machine{mac, box} {
		(&Stage{World: l.World, lab: l}).watch(m)
	}
	// Each comes over some account for a while, and what follows from it comes when somebody types again.
	over := func(d time.Duration, on, off func(*Account)) func() {
		a := all[draw.IntN(len(all))]
		return func() {
			l.tape.line("==== something comes over %s for %v", a.Name, d)
			l.set(a.Name, on)
			time.AfterFunc(d, func() { l.set(a.Name, off) })
		}
	}
	long := func() time.Duration { return seconds(5*60, 150*60) }
	unread := func() func() {
		return over(long(), func(a *Account) { a.NoUsage = true }, func(a *Account) { a.NoUsage = false })
	}
	some := []*Machine{mac, box}[draw.IntN(2)]
	l.happens(draw, 6+draw.IntN(8), mac.deploy, box.deploy, mac.restart, box.restart, some.pause(draw), unread(), unread(),
		func() { // one after the other: the page fails, and the daemon starts anew before it answers again
			for _, a := range all {
				if a.machine == some.id {
					l.set(a.Name, func(a *Account) { a.NoUsage = true })
				}
			}
			time.Sleep(20 * time.Minute)
			some.restart()
			time.Sleep(20 * time.Minute)
			for _, a := range all {
				l.set(a.Name, func(a *Account) { a.NoUsage = false })
			}
		},
		over(long(), func(a *Account) { a.old(2 * time.Hour) }, func(a *Account) { a.before, a.catchesUp = nil, time.Now() }),
		over(long(), func(a *Account) { a.Silent = []string{"the week", "an error", "a web page"}[len(a.Name)%3] }, func(a *Account) { a.Silent = "" }),
		over(long(), func(a *Account) { a.BarredTurns = !a.Codex }, func(a *Account) { a.BarredTurns = false; a.told = false }),
		over(long(), func(a *Account) { a.WorkspaceFull = a.Codex }, func(a *Account) { a.WorkspaceFull, a.hasMoney = false, time.Now() }),
		func() { // somebody uses up the five hours of one elsewhere
			a := all[draw.IntN(len(all))]
			l.set(a.Name, func(a *Account) { a.Five = 100 })
		},
		func() { // a provider gives a week back early
			l.set(all[0].Name, func(a *Account) { a.Week, a.Five, a.Fable = 0, 0, 0 })
		})
	l.busyDay(draw, with, mac)
}
