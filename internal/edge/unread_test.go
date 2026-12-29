//go:build edge

package edge

import (
	"fmt"
	"strings"
	"time"
)

func init() { scenarios = append(scenarios, unread...) }

// The usage page of an account refuses. For a quarter of an hour everybody goes by what it said last, on whichever machine the
// account is. It loses its week five days before the others, or somebody has put it first.
var unread = []Scenario{
	{"a-small-question-misjudges-an-account", virtual, func(s *Stage) {
		// While the usage page fails, the daemon asks a model for the limits. Anthropic refuses that now and then as if everything were
		// spent, though it takes each turn. Such an account got no new chat for days. The page and the question go out no more often than
		// for an account that is spent.
		m := s.lab.machine("mac")
		m.up()
		harbor, meadow := liked("harbor"), disliked("meadow")
		m.hold(harbor, meadow)
		warm := m.chat("warm", opus)
		s.quietly(func() {
			warm.turn()
			time.Sleep(10 * time.Minute)
			s.set("harbor", func(a *Account) { a.Silent, a.Misjudged = "an error", true })
		})
		plays := func(words string, play func()) {
			from := len(s.unbidden)
			s.quietly(play)
			pages, questions := 0, 0
			for _, u := range s.unbidden[from:] {
				if u.account == "harbor" && strings.Contains(u.what, "/usage") {
					pages++
				} else if u.account == "harbor" && strings.Contains(u.what, "/messages") {
					questions++
				}
			}
			var by string
			s.quietly(func() { by = m.chat(fmt.Sprintf("new-%d", from), opus).turn().By })
			s.say("%s: its page is asked for %d times, and a model %d times. Then a new chat goes to %s", words, pages, questions, by)
		}
		plays("a chat works on it for an hour", func() {
			for range 20 {
				warm.turn()
				time.Sleep(3 * time.Minute)
			}
		})
		plays("somebody looks for a quarter of an hour while its chat works", func() {
			for range 30 {
				m.page()
				warm.turn()
				time.Sleep(30 * time.Second)
			}
		})
		plays("a night of eight hours", func() { time.Sleep(8 * time.Hour) })
		s.set("meadow", func(a *Account) { a.Five = 100 })
		s.say("the five hours of meadow are used up")
		m.chat("late", opus).until(10*time.Second, 3)
		s.set("meadow", func(a *Account) { a.Five = 0 })
		s.quietly(func() {
			for range 5 {
				time.Sleep(time.Minute)
				m.page()
			}
		})
		s.set("harbor", func(a *Account) { a.Week = 100 })
		s.say("meadow has room again, and harbor is spent indeed")
		warm.turn()
	}},
	{"a-page-refuses-and-chats-go-on-to-its-account", virtual, func(s *Stage) {
		for n, c := range []struct {
			words        string
			codex, first bool
			names        time.Duration // when it may be asked again, as it says
			refuses      time.Duration
			every        time.Duration // a new chat comes from each machine, ten times
		}{
			{"Codex", true, false, 0, 12 * time.Minute, time.Minute},
			{"Claude", false, false, 0, 12 * time.Minute, time.Minute},
			{"Codex, and somebody has put the account first", true, true, 0, 12 * time.Minute, time.Minute},
			// It would answer again after five minutes. Until 2026-12-24 nobody asked it for the three hours that it named.
			{"Codex, for five minutes, and it names three hours", true, false, 3 * time.Hour, 5 * time.Minute, 6 * time.Minute},
		} {
			name := func(a string) string { return fmt.Sprintf("%s%d", a, n) }
			mac, box := s.lab.machine(name("mac")), s.lab.machine(name("box")).box()
			mac.up()
			box.up()
			mac.hold(&Account{Name: name("m"), Codex: c.codex, Week: 60, WeekRolls: hours(140)})
			b := &Account{Name: name("b"), Codex: c.codex, Week: 30, WeekRolls: hours(20)}
			if c.first { // else it would be the last
				b.WeekRolls = hours(160)
			}
			box.hold(b, &Account{Name: name("d"), Codex: c.codex, Week: 70, WeekRolls: hours(150)})
			mac.knows(box)
			if c.first {
				box.call("POST", "/_subrouter/first", map[string]any{"provider": "codex", "account": box.row(box.page(), b).ID, "until": time.Now().Add(5 * time.Hour).UTC()})
			}
			time.Sleep(20 * time.Minute)
			s.set(b.Name, func(a *Account) {
				a.SaysWhen, a.SaysFor, a.Refused = c.names > 0, c.names, []span{{time.Now(), time.Now().Add(c.refuses)}}
			})
			went := map[*Machine]int{}
			s.quietly(func() {
				for i := range 10 {
					time.Sleep(c.every)
					for _, from := range []*Machine{mac, box} {
						if from.chat(fmt.Sprintf("%s-%d", from.name, i), map[bool]string{false: opus, true: gpt}[c.codex]).turn().By == b.Name {
							went[from]++
						}
					}
				}
			})
			s.say("%s: the usage page of a box's account refuses. Of ten new chats in %d minutes %d go to it from the laptop, and %d from the box", c.words, int(c.every.Minutes()*10), went[mac], went[box])
			if went[mac] < 10 {
				s.judge.broke(weekSpentToTheEnd, "%s: %d of ten new chats of the laptop pass over a box's account whose usage page refuses, and the box's own go there", c.words, 10-went[mac])
			}
			mac.leaves()
			box.leaves()
		}
	}},
}
