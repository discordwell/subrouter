//go:build edge

package edge

import (
	"fmt"
	"time"
)

func init() { scenarios = append(scenarios, unread...) }

// The usage page of an account refuses. For a quarter of an hour everybody goes by what it said last, on whichever machine the
// account is. It loses its week five days before the others, or somebody has put it first.
var unread = []Scenario{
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
