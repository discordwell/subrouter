//go:build edge

package edge

import (
	"fmt"
	"strings"
	"time"
)

var crossing = []Scenario{
	{"what-was-said-before-a-claim", virtual, func(s *Stage) {
		// A reset gives a week back at one moment. What a provider said before it and what comes after it tells nothing of the new
		// week, whether it is a turn's answer, a refusal or the usage page. Each is played twice, and the second time nobody can read
		// the usage page after the claim.
		const late = 10 * time.Second
		s.World.byHand = true
		n := -1
		for _, c := range []struct {
			words  string
			model  string
			used   float64
			answer Answer // the first turn's. Without one it is the usage page that is late
			fable  bool
			socket bool
		}{
			{words: "nothing", model: opus, used: 100, answer: Answer{Slow: -1}},
			{words: "Claude answers a turn", model: opus, used: 98, answer: Answer{Slow: late}},
			{words: "Claude refuses a turn", model: opus, used: 100, answer: Answer{Wall: "7d", Slow: late}},
			{words: "Claude's usage page answers", model: opus, used: 100},
			{words: "Claude answers a turn of Fable, and the reset is for Fable", model: fable, used: 98, answer: Answer{Slow: late}, fable: true},
			{words: "Claude refuses a turn of Fable, and the reset is for Fable", model: fable, used: 100, answer: Answer{Wall: "7d_oi", Slow: late}, fable: true},
			{words: "Codex refuses a turn", model: gpt, used: 100, answer: Answer{Wall: "7d", Slow: late}},
			{words: "Codex refuses a turn on its socket", model: gpt, used: 100, answer: Answer{Wall: "7d", Slow: late}, socket: true},
			{words: "Codex's usage page answers", model: gpt, used: 100},
		} {
			for _, shy := range []bool{false, true} {
				n++
				m := s.lab.machine(fmt.Sprintf("m%d", n), "SUBROUTER_AUTO_RESET=")
				m.up()
				a := &Account{Name: fmt.Sprintf("a%d", n), Codex: c.model == gpt, Week: c.used, WeekRolls: hours(100), Resets: []*Reset{{ID: "reset_0", Fable: c.fable, Ends: time.Now().Add(500 * time.Hour)}}, ShyAfterClaim: shy}
				if c.fable {
					a.Week, a.Fable = 60, c.used
				}
				m.hold(a, &Account{Name: fmt.Sprintf("b%d", n), Codex: a.Codex, Week: 90, Fable: 90, WeekRolls: hours(160)})
				time.Sleep(3 * time.Minute)
				by, got, answered := "", "", make(chan bool)
				s.quietly(func() {
					first := m.chat(fmt.Sprintf("m%d-first", n), c.model)
					if first.pin = a.Name; a.Codex { // the daemon knows such an account by another name
						first.headers = []string{"X-Subrouter-Account-ID", m.inside(a)}
					}
					if c.answer.usual() {
						s.mu.Lock()
						s.claiming = func(what string) time.Duration {
							if s.claiming = nil; what == "a reading" {
								return late
							}
							return 0
						}
						s.mu.Unlock()
					} else if c.answer.Slow > 0 {
						s.set(a.Name, func(a *Account) { a.Next = []Answer{c.answer} })
					}
					go func() {
						switch {
						case c.answer.Slow < 0:
						case c.answer.usual():
							m.page()
						case c.socket:
							got = fmt.Sprintf(" The turn gets %d.", first.SocketTurn().Code)
						default:
							got = fmt.Sprintf(" The turn gets %d.", first.turn().Code)
						}
						close(answered)
					}()
					time.Sleep(5 * time.Second)
					who := a.Name
					if a.Codex {
						who = m.inside(a)
					}
					must1(m.tries(map[bool]string{false: "claude", true: "codex"}[a.Codex], "reset", who, "--yes"))
					s.watch(m)
					<-answered
					time.Sleep(late)
					for minute := range 12 {
						if time.Sleep(time.Minute); minute%4 == 0 {
							by += m.chat(fmt.Sprintf("m%d-%d", n, minute), c.model).turn().By[:1]
						}
					}
				})
				said := []string{}
				for _, w := range m.row(m.page(), a).Windows {
					said = append(said, fmt.Sprintf("%s %.0f%%", w.Name, w.UsedPercent))
				}
				s.say("%s ten seconds late, over a claim%s:%s New chats go to %s, and the page says %s", c.words, map[bool]string{true: ", and nobody can read the page then"}[shy], got, by, strings.Join(said, ", "))
				if a.used() != "1" {
					s.judge.broke(resetOnceNeverLapses, "%s: the reset is used %s times", c.words, a.used())
				}
				m.leaves()
			}
		}
	}},
	{"a-reading-that-crosses-a-refusal", virtual, func(s *Stage) {
		// The usage page is asked while the account has a little left, a turn is refused meanwhile, and the page's answer comes after
		// that with the figures from before. Then nobody can read it for an hour. The refusal is the newer news.
		for n, c := range []struct {
			words, model string
			hits         func(*Account)
		}{
			{"Claude, the week", opus, func(a *Account) { a.Week = 100 }},
			{"Claude, the five hours", opus, func(a *Account) { a.Five = 100 }},
			{"Claude, Fable", fable, func(a *Account) { a.Fable = 100 }},
			{"Codex, the week", gpt, func(a *Account) { a.Week = 100 }},
		} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			a := &Account{Name: fmt.Sprintf("a%d", n), Codex: c.model == gpt, Week: 90, WeekRolls: hours(20), FiveRolls: hours(4)}
			m.hold(a, &Account{Name: fmt.Sprintf("b%d", n), Codex: a.Codex, Week: 60, WeekRolls: hours(160)})
			by, refused := "", 0
			s.quietly(func() {
				first := m.chat(fmt.Sprintf("m%d-first", n), c.model)
				first.turn()
				time.Sleep(3 * time.Minute)
				s.mu.Lock()
				s.claiming = func(string) time.Duration { s.claiming = nil; return 10 * time.Second }
				s.mu.Unlock()
				go m.page()
				time.Sleep(4 * time.Second)
				s.set(a.Name, func(a *Account) { c.hits(a); a.NoUsage = true })
				first.turn()
				s.mu.Lock()
				from := len(s.calls)
				s.mu.Unlock()
				for range 6 {
					time.Sleep(3 * time.Minute)
					by += m.chat(fmt.Sprintf("m%d-%d", n, len(by)), c.model).turn().By[:1]
				}
				s.mu.Lock()
				for _, call := range s.calls[from:] {
					if call.Account == a.Name && call.Kind == "wall" {
						refused++
					}
				}
				s.mu.Unlock()
			})
			s.say("%s: new chats go to %s, and the first account refuses %d more", c.words, by, refused)
			m.leaves()
		}
	}},
}
