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
		}{{"Codex", true, false}, {"Claude", false, false}, {"Codex, and somebody has put the account first", true, true}} {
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
			s.set(b.Name, func(a *Account) { a.Refused = []span{{time.Now(), time.Now().Add(12 * time.Minute)}} })
			went := map[*Machine]int{}
			s.quietly(func() {
				for i := range 10 {
					time.Sleep(time.Minute)
					for _, from := range []*Machine{mac, box} {
						if from.chat(fmt.Sprintf("%s-%d", from.name, i), map[bool]string{false: opus, true: gpt}[c.codex]).turn().By == b.Name {
							went[from]++
						}
					}
				}
			})
			s.say("%s: the usage page of a box's account refuses. Of ten new chats in ten minutes %d go to it from the laptop, and %d from the box", c.words, went[mac], went[box])
			if went[mac] < 10 {
				s.judge.broke(weekSpentToTheEnd, "%s: %d of ten new chats of the laptop pass over a box's account whose usage page refuses, and the box's own go there", c.words, 10-went[mac])
			}
			mac.leaves()
			box.leaves()
		}
	}},
	{"a-page-refuses-once-and-names-three-hours", virtual, func(s *Stage) {
		// OpenAI would answer again after five minutes. The account loses its week five days before the laptop's own.
		mac, box := s.lab.machine("mac"), s.lab.machine("box").box()
		mac.up()
		box.up()
		mac.hold(&Account{Name: "m", Codex: true, Week: 60, WeekRolls: hours(140)})
		box.hold(&Account{Name: "b", Codex: true, Week: 30, WeekRolls: hours(20)})
		mac.knows(box)
		time.Sleep(20 * time.Minute)
		s.set("b", func(a *Account) {
			a.SaysWhen, a.SaysFor, a.Refused = true, 3*time.Hour, []span{{time.Now(), time.Now().Add(5 * time.Minute)}}
		})
		went := 0
		s.quietly(func() {
			for i := range 12 {
				time.Sleep(5 * time.Minute)
				if mac.chat(fmt.Sprintf("s%d", i), gpt).turn().By == "b" {
					went++
				}
			}
		})
		s.say("OpenAI refuses one look at the limits of a box's account and names three hours. Of twelve new chats in the next hour %d go to it from the laptop", went)
		if went < 12 {
			s.judge.broke(weekSpentToTheEnd, "%d of twelve new chats of the laptop pass over a box's account that OpenAI would show again", 12-went)
		}
	}},
}
