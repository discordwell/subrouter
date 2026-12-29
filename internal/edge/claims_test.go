//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func in(days float64) time.Time { return time.Now().Add(time.Duration(days * float64(day))) }

// replacedInAClaim has a worker leave at each moment of a claim, while the week is used up and while the reset is in its last
// hour. The reset is used once, whoever has to finish.
func (s *Stage) replacedInAClaim(begins, goesOn func(*Machine)) {
	const (
		before   = "before the claim is sent"
		unread   = "before the claim is sent, and it never is, since the reading before it fails"
		sent     = "after it is sent and before its answer"
		refused  = "after it is sent and before Anthropic refuses it"
		answered = "after its answer and before that is written down"
		lost     = "after its answer got lost"
	)
	var results []string
	play := func(codex, ending bool, moment, change string) {
		name := fmt.Sprintf("a%d", len(s.lab.machines)+1)
		m := s.lab.machine("m-" + name)
		begins(m)
		m.up()
		a := &Account{Name: name, Week: 99.5, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", Ends: in(2)}, {ID: "week_reset_1", Ends: in(3)}}}
		if ending {
			a.Week, a.Resets = 60, []*Reset{{ID: "week_reset_0", Ends: time.Now().Add(80 * time.Minute)}}
		}
		if a.Codex = codex; codex {
			for i, r := range a.Resets {
				r.ID = fmt.Sprintf("credit_%d", i)
			}
		}
		m.hold(a)
		c := m.chat("s-"+name, map[bool]string{false: opus, true: gpt}[codex])
		c.turn()
		var hit time.Time
		replace := func() {
			hit = time.Now()
			time.AfterFunc(time.Second, func() {
				m.full.Store(false)
				switch goesOn(m); change {
				case "a handover":
					m.deploy()
				case "a restart":
					m.restart()
				}
			})
		}
		s.mu.Lock()
		switch moment {
		case lost:
			s.lostClaims = 1
		case refused:
			s.refusedClaims = 1
		}
		s.claiming = func(what string) time.Duration {
			begun, _ := filepath.Glob(filepath.Join(m.home, ".subrouter/auto-reset/*.json"))
			long := map[string]time.Duration{before: 5 * time.Second, unread: 15 * time.Second, sent: 5 * time.Second, refused: 5 * time.Second}[moment]
			switch reading := what == "a reading"; {
			case what == "a list" || len(begun) == 0 || reading != (moment == before || moment == unread):
				return 0
			case !hit.IsZero() && time.Since(hit) < time.Second:
				return long // the daemon reads for the claim and for other reasons at once
			case !hit.IsZero():
				return 0
			}
			m.full.Store(moment == answered)
			replace()
			return long // the program waits ten seconds for a reading
		}
		s.mu.Unlock()
		if !ending {
			s.set(name, func(a *Account) { a.Week = 100 })
		}
		for i := range 9 {
			c.until(30*time.Second, 4)
			time.Sleep(10 * time.Minute)
			if i == 3 {
				m.settle() // somebody looks after the replacement: only then does a new worker learn of a Codex credit in time
			}
		}
		used := 0
		for _, r := range s.account(name).Resets {
			used += len(r.Claimed)
		}
		s.mu.Lock()
		s.claiming, s.lostClaims, s.refusedClaims = nil, 0, 0
		s.mu.Unlock()
		if m.stop(); hit.IsZero() {
			m.stuck("the moment never came: %s", moment)
		}
		line := fmt.Sprintf("%s, %s, %s %s: %d used", map[bool]string{false: "Claude", true: "Codex"}[codex], map[bool]string{true: "a reset in its last hour", false: "a week that is used up"}[ending], change, moment, used)
		if results = append(results, line); used != 1 {
			s.judge.broke(resetOnceNeverLapses, "%s", line)
		}
	}
	s.quietly(func() {
		for n := range 2 * 2 * 6 * 3 {
			codex, ending := n/36 == 1, n/18%2 == 1
			moment, change := []string{before, unread, sent, refused, answered, lost}[n/3%6], []string{"nothing", "a handover", "a restart"}[n%3]
			if moment == refused && (codex || !ending) {
				continue // a refused claim holds back the next one, but for Claude in the last hour (PATCHES §160.2)
			}
			play(codex, ending, moment, change)
		}
	})
	for _, line := range results {
		s.say("%s", line)
	}
}

// refusedHour is the night in which the resets of twelve accounts end at the same minute, and Anthropic refuses every reading
// from 65 minutes before (the owner's resets of 2026-12-25: PATCHES §169). The answer to one claim gets lost. On each machine two
// accounts are never idle. Those hold a second reset, which lasts for weeks.
func (s *Stage) refusedHour() {
	s.burn = 0.005
	mac, one, two := s.lab.machine("mac"), s.lab.machine("one").box(), s.lab.machine("two").box()
	ends := time.Now().Add(4 * time.Hour)
	var all []*Account
	for i, m := range []*Machine{mac, one, two} {
		m.up()
		for j := range 4 {
			a := &Account{Name: fmt.Sprintf("%s%d", m.name, j), Week: float64(30 + 15*j + 3*i), WeekRolls: hours(60 + 10*float64(j)), Resets: []*Reset{{ID: fmt.Sprintf("week_reset_%s%d", m.name, j), Ends: ends}}}
			if j < 2 {
				a.Resets = append(a.Resets, &Reset{ID: "week_reset_later_" + a.Name, Ends: ends.Add(20 * day)})
			}
			m.hold(a)
			all = append(all, a)
		}
	}
	mac.knows(one, two)
	one.knows(two)
	two.knows(one)
	time.Sleep(time.Minute)
	type seen struct {
		turns, refused, moved int
		slowest               time.Duration
	}
	agents := make([]seen, 6)
	s.quietly(func() {
		var busy sync.WaitGroup
		for i, m := range []*Machine{mac, one, two} {
			s.watch(m)
			for j := range 2 {
				busy.Go(func() {
					at, c := &agents[2*i+j], m.chat(fmt.Sprintf("%s-s%d", m.name, j), opus)
					home := fmt.Sprintf("%s%d", m.name, j)
					c.pin = home
					c.turn()
					c.pin = "" // it lives there now
					for time.Now().Before(ends.Add(30 * time.Minute)) {
						time.Sleep(time.Duration(15+5*i+j) * time.Second)
						a := c.turn()
						at.turns++
						at.slowest = max(at.slowest, a.Took)
						if a.Code != 200 {
							at.refused++
						} else if a.By != home {
							at.moved++
						}
					}
				})
			}
		}
		time.Sleep(time.Until(ends.Add(-65 * time.Minute)))
		for _, a := range all {
			s.set(a.Name, func(a *Account) { a.NoUsage = true })
		}
		s.mu.Lock()
		s.lostClaims = 1
		s.mu.Unlock()
		time.Sleep(time.Until(ends.Add(10 * time.Minute)))
		for _, a := range all {
			s.set(a.Name, func(a *Account) { a.NoUsage = false })
		}
		busy.Wait()
	})
	s.say("the answer to a claim got lost: %s", strings.Join(s.lostBy, " "))
	for _, a := range all {
		line, first := "is not used", a.Resets[0]
		if n := len(first.Claimed); n > 0 {
			line = fmt.Sprintf("is used %d times, %d minutes before it ends", n, int(ends.Sub(first.Claimed[0]).Minutes()))
		}
		if len(a.Resets) > 1 {
			line += fmt.Sprintf(", and its later one %d times", len(a.Resets[1].Claimed))
		}
		if s.say("the reset of %s %s", a.Name, line); len(first.Claimed) != 1 || len(a.Resets) > 1 && len(a.Resets[1].Claimed) > 0 {
			s.judge.broke(resetOnceNeverLapses, "nobody could read the last hour of the reset of %s: it %s", a.Name, line)
		}
	}
	for i, at := range agents {
		s.say("the agent on %s that is never idle: %d turns, %d refused, %d on another account, none slower than %d seconds", all[i/2*4].Name[:3]+fmt.Sprint(i%2), at.turns, at.refused, at.moved, int(at.slowest.Seconds())+1)
	}
}

var claims = []Scenario{
	{"twelve-resets-end-while-nobody-can-read-them-and-an-answer-is-lost", long, (*Stage).refusedHour},
	{"a-reset-is-claimed-at-the-wall", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 99.5, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", Ends: in(2)}}})
		c := d.chat("s1", opus)
		c.turn()
		s.set("a1", func(a *Account) { a.Week = 100 })
		c.turn()
		c.turn()
		s.set("a1", func(a *Account) { a.Week = 100 })
		c.turn()
	}},
	{"a-restart-right-after-a-claim", virtual, func(s *Stage) {
		// What the last worker saved of the account is from before the claim: its week was spent. The next one may not go by that, or the
		// week that the claim gave back is not used before its old roll, since an account that waits is not read again.
		s.World.byHand = true
		for n, codex := range []bool{false, false, true, true} {
			name := func(a string) string { return fmt.Sprintf("%s%d", a, n) }
			m := s.lab.machine(name("m"), "SUBROUTER_AUTO_RESET=")
			m.up()
			a := &Account{Name: name("back"), Codex: codex, Week: 95, WeekRolls: hours(100), Resets: []*Reset{{ID: name("reset_"), Ends: in(20)}}}
			s.quietly(func() { m.hold(a, &Account{Name: name("other"), Codex: codex, Week: 90, WeekRolls: hours(150)}) })
			model, command := opus, []string{"claude", "reset", a.Name, "--yes"}
			if codex {
				model, command = gpt, []string{"codex", "reset", a.Name + "@example.com", "--yes"}
			}
			how := []string{"restart", "handover"}[n%2]
			var went []string
			s.quietly(func() {
				s.set(a.Name, func(a *Account) { a.Week = 100 })
				m.settle()
				m.says(command...)
				[]func(){m.restart, m.deploy}[n%2]()
				time.Sleep(5 * time.Second)
				for i := range 3 {
					went = append(went, m.chat(fmt.Sprintf("%s-%d", name("new"), i), model).turn().By)
				}
			})
			s.say("%s, a %s a second after the claim: %d used, and three new chats go to %s", map[bool]string{false: "Claude", true: "Codex"}[codex], how, len(a.Resets[0].Claimed), strings.Join(went, ", "))
			m.leaves()
		}
	}},
	{"the-answer-to-a-claim-is-lost", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 99.5, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", Ends: in(2)}, {ID: "week_reset_1", Ends: in(3)}}})
		c := d.chat("s1", opus)
		c.turn()
		s.set("a1", func(a *Account) { a.Week = 100 })
		s.mu.Lock()
		s.lostClaims = 1
		s.mu.Unlock()
		c.until(30*time.Second, 10)
		time.Sleep(20 * time.Minute)
		c.turn()
		s.say("%d resets are left of two", len(s.account("a1").held(time.Now())))
	}},
	{"no-reading-after-a-claim", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 50, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", Ends: in(2)}}}, &Account{Name: "a2", Week: 97, WeekRolls: hours(150)})
		c := d.chat("s1", opus)
		c.turn()
		// Nor can a reading tell what became of a claim that is given up before its answer, which takes long.
		s.set("a1", func(a *Account) {
			a.Week, a.ShyAfterClaim, a.NextClaims = 100, true, []ClaimAnswer{{Slow: 20 * time.Second}}
		})
		c.until(10*time.Second, 5)
		s.say("the usage page refuses every question after the claim")
		for range 3 {
			c.turn()
			time.Sleep(time.Minute)
		}
	}},
	{"a-reset-that-needs-a-limit-in-its-last-hour", virtual, func(s *Stage) { // a try below the limit uses nothing, and is no answer to a chat that meets it
		s.burn, s.claiming = 0.01, func(what string) time.Duration {
			if what == "a claim" {
				return 5 * time.Second
			}
			return 0
		}
		for n, c := range []struct {
			words string
			meets func(*Account) bool
		}{
			{"34 minutes before the reset ends", func(a *Account) bool { return time.Until(a.Resets[0].Ends) <= 34*time.Minute }},
			{"4 minutes before the reset ends", func(a *Account) bool { return time.Until(a.Resets[0].Ends) <= 4*time.Minute }},
			{"while Anthropic still thinks about a try", func(a *Account) bool { return len(a.claims) == 3 }},
		} {
			a := &Account{Name: fmt.Sprintf("a%d", n), Week: 60, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", NeedsLimit: true, Ends: time.Now().Add(3 * time.Hour)}}}
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			m.hold(a)
			refused := 0
			s.quietly(func() {
				chat := m.chat(fmt.Sprintf("s%d", n), opus)
				for range 12 {
					chat.turn()
					time.Sleep(10 * time.Minute)
				}
				for !c.meets(a) && time.Now().Before(a.Resets[0].Ends) {
					time.Sleep(3 * time.Second) // less than a claim takes here
				}
				s.set(a.Name, func(a *Account) { a.Week = 100 })
				for range 10 {
					if chat.turn().Code != 200 {
						refused++
					}
					time.Sleep(30 * time.Second)
				}
			})
			s.say("a chat meets the limit %s: %s; %d of its next 10 turns refused", c.words, a.requests(), refused)
			m.leaves()
		}
		s.lapsed()
	}},
	{"a-worker-is-replaced-in-the-middle-of-a-claim", long, func(s *Stage) {
		s.replacedInAClaim(func(*Machine) {}, func(*Machine) {})
	}},
	{"a-machine-starts-in-the-last-hour-of-a-reset", virtual, func(s *Stage) {
		for n := range 2 * 3 {
			codex, looks := n/3 == 1, []string{"somebody runs sr status once", "a laptop works on another account there", "nobody asks it anything"}[n%3]
			kind, model := "Claude", opus
			if codex {
				kind, model = "Codex", gpt
			}
			a := &Account{Name: fmt.Sprintf("r%d", n), Codex: codex, Week: 60, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", Ends: time.Now().Add(3 * time.Hour)}}}
			m := s.lab.machine(fmt.Sprintf("m%d", n)).box()
			m.up()
			m.hold(a)
			s.quietly(func() {
				time.Sleep(time.Hour)
				m.stop()
				time.Sleep(85 * time.Minute)
				m.start()
				switch n % 3 {
				case 0:
					m.says("status")
				case 1:
					m.hold(&Account{Name: fmt.Sprintf("o%d", n), Codex: codex, Week: 20, WeekRolls: hours(30)})
					mac := s.lab.machine(fmt.Sprintf("mac%d", n))
					mac.up()
					mac.knows(m)
					c := mac.chat(fmt.Sprintf("s%d", n), model)
					for range 4 {
						c.turn()
						time.Sleep(5 * time.Minute)
					}
				}
				time.Sleep(40 * time.Minute)
			})
			m.stop()
			used := len(s.account(a.Name).Resets[0].Claimed)
			s.say("%s, a box starts 35 minutes before the reset ends, and %s: %d used", kind, looks, used)
			if used != 1 {
				s.judge.broke(resetOnceNeverLapses, "a reset for %s ran out unused on a box that had started 35 minutes before", kind)
			}
		}
	}},
	{"an-account-that-is-never-idle-holds-a-reset", long, func(s *Stage) { // the owner's boxes on 2026-12-23: PATCHES §167
		s.burn = 0.005
		for n := range 2 * 3 {
			change, asks := []string{"a handover", "a restart"}[n/3], []string{"nobody asks", "somebody asks every minute", "somebody asks every minute and Anthropic answers one reading in six"}[n%3]
			busy := &Account{Name: fmt.Sprintf("busy%d", n), Week: 40, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", Ends: time.Now().Add(4*time.Hour + 30*time.Minute)}}}
			other := &Account{Name: fmt.Sprintf("other%d", n), Week: 40, WeekRolls: hours(60)}
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			m.hold(busy)
			known, by := 0, "nobody, since none was sent"
			s.quietly(func() {
				chats := []*Chat{m.chat(fmt.Sprintf("m%d-s0", n), opus), m.chat(fmt.Sprintf("m%d-s1", n), opus)}
				works := func(d time.Duration, asked bool) {
					for until := time.Now().Add(d); time.Now().Before(until); {
						for range 3 {
							for _, c := range chats {
								c.turn()
								time.Sleep(10 * time.Second)
							}
						}
						if asked {
							known += m.knowsTheResetOf(busy)
						}
					}
				}
				works(5*time.Minute, false) // they live on it now
				m.hold(other)
				works(5*time.Minute, false)
				if n%3 == 2 {
					s.set(busy.Name, func(a *Account) { a.Seldom = 6 })
				}
				[]func(){m.deploy, m.restart}[n/3]()
				works(time.Hour, n%3 > 0)
				known = 0
				works(time.Hour, n%3 > 0)
				if n%3 == 1 {
					by = m.chat(fmt.Sprintf("m%d-new", n), opus).turn().By
				}
				k := known
				works(time.Until(busy.Resets[0].Ends), n%3 > 0)
				known = k
			})
			m.stop()
			used := len(busy.Resets[0].Claimed)
			left := time.Duration(0)
			if used > 0 {
				left = busy.Resets[0].Ends.Sub(busy.Resets[0].Claimed[0])
			}
			s.say("%s, %s: the reset of an account that is never idle is used %d times, %d minutes before it ends", change, asks, used, int(left.Minutes()))
			if used != 1 {
				s.judge.broke(resetOnceNeverLapses, "%s, %s: the reset of an account that is never idle ran out unused", change, asks)
			}
			if n%3 == 0 {
				continue
			}
			s.say("in the second hour it is known in %d of 60 minutes. A new chat goes to %s", known, by)
			if known < 60 || n%3 == 1 && by != busy.Name {
				s.judge.broke(resetOnceNeverLapses, "%s, %s: known in %d of 60 minutes, and a new chat goes to %s", change, asks, known, by)
			}
		}
	}},
	{"the-record-of-a-claim-is-torn", virtual, func(s *Stage) {
		// The answer to a claim gets lost, and so does what the daemon wrote down of it. The usage page goes on with the old figures.
		var all []fate
		for _, codex := range []bool{false, true} {
			f := answered(codex, true, "with a connection that closes, and a minute later its record is torn and the daemon restarted", "1 0", ClaimAnswer{Lost: true})
			f.idle, f.hold[0].Behind = true, 3*time.Hour
			f.meanwhile = func(m *Machine) {
				m.claimed(func() {
					for _, file := range must1(filepath.Glob(filepath.Join(m.home, ".subrouter/auto-reset/*.json"))) {
						text := must1(os.ReadFile(file))
						must(os.WriteFile(file, text[:len(text)/2], 0o600))
					}
					m.restart()
					m.settle()
				})
			}
			all = append(all, f)
		}
		s.fates(all)
	}},
	{"something-happens-to-a-busy-account-before-the-last-hour-of-its-reset", long, func(s *Stage) {
		// Turns come every ten seconds, so their answers alone keep the figures fresh. The laptop's own account was like that on
		// 2026-12-23: after an outage at 09:41 UTC its page knew no reset for 78 minutes, with fresh figures all the time.
		s.burn = 0.005
		n := 0
		for _, looks := range []bool{true, false} {
			for _, c := range []struct {
				words string
				do    func(*Machine, *Account)
			}{
				{"nothing", func(*Machine, *Account) {}},
				{"no provider for four minutes", func(m *Machine, _ *Account) {
					s.lab.closed(Trouble{From: m.id, To: "provider", Err: noName}, 4*time.Minute)
				}},
				{"the daemon renews the login", nil},
				{"Claude Code renews the login", func(m *Machine, a *Account) { m.claudeCodeRenews(a, 2*time.Second) }},
				{"no provider for four minutes, and Claude Code renews the login after that", func(m *Machine, a *Account) {
					s.lab.closed(Trouble{From: m.id, To: "provider", Err: noName}, 4*time.Minute)
					time.Sleep(4 * time.Minute)
					m.claudeCodeRenews(a, 2*time.Second)
				}},
			} {
				m := s.lab.machine(fmt.Sprintf("m%d", n))
				m.up()
				a := &Account{Name: fmt.Sprintf("a%d", n), Week: 40, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", Ends: time.Now().Add(3 * time.Hour)}}}
				if n++; c.do == nil {
					a.LoginFor, c.do = 105*time.Minute, func(*Machine, *Account) {}
				}
				m.hold(a)
				if looks {
					s.watch(m)
				}
				known := 0
				s.quietly(func() {
					time.AfterFunc(105*time.Minute, func() { c.do(m, a) })
					for _, chat := range []*Chat{m.chat(a.Name+"-s0", opus), m.chat(a.Name+"-s1", opus)} {
						go func() {
							for time.Now().Before(a.Resets[0].Ends.Add(5 * time.Minute)) {
								chat.turn()
								time.Sleep(20 * time.Second)
							}
						}()
						time.Sleep(10 * time.Second)
					}
					for i := range 75 {
						time.Sleep(time.Until(a.Resets[0].Ends.Add(time.Duration(i-75) * time.Minute)))
						if looks {
							known += m.knowsTheResetOf(a)
						}
					}
					time.Sleep(time.Until(a.Resets[0].Ends.Add(6 * time.Minute)))
				})
				m.leaves()
				said := "is not used"
				if used := a.Resets[0].Claimed; len(used) > 0 {
					said = fmt.Sprintf("is used %d minutes before it ends", int(a.Resets[0].Ends.Sub(used[0]).Minutes()))
				} else {
					s.judge.broke(resetOnceNeverLapses, "%s, 75 minutes before the end: the reset of %s ran out unused", c.words, a.Name)
				}
				s.say("somebody looks: %v. 75 minutes before the end: %s. The reset %s, and the page knew it in about %d of 75 minutes", looks, c.words, said, (known+2)/5*5)
			}
		}
	}},
	{"a-reading-says-that-the-week-is-spent-before-a-chat-does", virtual, func(s *Stage) {
		// Nobody has been refused yet. The chats wait for the reset, and don't leave the week that it brings.
		m := s.daemon("mac").(*Machine)
		m.hold(&Account{Name: "m1", Week: 98, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset", Ends: time.Now().Add(40 * time.Hour)}}}, &Account{Name: "m2", Week: 10, WeekRolls: hours(120)})
		chats := []*Chat{m.chat("s0", opus), m.chat("s1", opus), m.chat("s2", opus)}
		for _, c := range chats {
			c.turn()
		}
		time.Sleep(3 * time.Minute)
		s.set("m1", func(a *Account) { a.Week = 100 })
		m.settle()
		m.page()
		s.say("somebody reads the usage page")
		for _, c := range chats {
			c.turn()
		}
		s.say("the reset is used %d times", len(s.account("m1").Resets[0].Claimed))
	}},
	{"a-week-refills-before-its-reset-ends", long, func(s *Stage) {
		// The laptop's own account of 2026-12-23: 6% left, a free week in 18 hours, and a reset good for 19 hours after that. Six
		// agents work on there, each starting a new chat every half hour, and a box has room for all of them.
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 94, WeekRolls: hours(18), Resets: []*Reset{{ID: "week_reset", Ends: time.Now().Add(37 * time.Hour)}}}},
			[]*Account{{Name: "b1", Week: 10, WeekRolls: hours(120)}})
		s.watch(mac)
		s.burn, s.five = 0.125, 5 // of a turn of five minutes: 0.015 of a week an hour, and no five-hour limit in the way
		s.mu.Lock()
		s.fault = func(string, int) Answer { return Answer{Drips: time.Minute} } // five minutes
		s.mu.Unlock()
		began, moved := time.Now(), 0
		s.quietly(func() {
			var all sync.WaitGroup
			var mu sync.Mutex
			for i := range 6 {
				time.Sleep(3 * time.Minute)
				all.Go(func() {
					for n := 0; time.Since(began) < 17*time.Hour; n++ {
						c := mac.chat(fmt.Sprintf("s%d-%d", i, n), opus)
						for range 6 {
							was := c.was
							if c.turn(); was != "" && c.was != was {
								mu.Lock()
								moved++
								mu.Unlock()
							}
							time.Sleep(10 * time.Second)
						}
					}
				})
			}
			all.Wait()
		})
		a := s.account("m1")
		if len(a.Resets[0].Claimed) == 0 {
			s.say("the reset is not used before the week refills, and %.0f%% of the week is left", 100-a.Week)
			s.judge.broke(resetOnceNeverLapses, "six agents had 18 hours for what was left of m1 and the week behind its reset, and its reset was not used")
			return
		}
		s.say("the reset is used in hour %d, an hour before the refill %.0f0%% of its week is spent, and %d chats changed their account", int(a.Resets[0].Claimed[0].Sub(began).Hours())+1, a.Week/10, moved)
	}},
	{"chats-of-long-ago-are-no-work-on-an-account", long, func(s *Stage) {
		// Three accounts are spent and hold resets that last for weeks. On each there was one chat, four hours ago. Three chats work
		// on a fourth account, so the pool needs one more week and not three.
		for n, change := range []string{"nothing", "a handover", "a restart"} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			var empty []*Account
			for i := range 3 {
				empty = append(empty, &Account{Name: fmt.Sprintf("e%d-%d", n, i), Week: 90, WeekRolls: time.Now().Add(120 * time.Hour), Resets: []*Reset{{ID: fmt.Sprintf("week_reset_%d_%d", n, i), Ends: in(25)}}})
			}
			m.hold(append(empty, &Account{Name: fmt.Sprintf("f%d", n), Week: 30, WeekRolls: time.Now().Add(130 * time.Hour)})...)
			used := 0
			s.quietly(func() {
				for _, e := range empty {
					c := m.chat("old-"+e.Name, opus)
					c.pin = e.Name
					c.turn()
				}
				time.Sleep(4 * time.Hour)
				switch change {
				case "a handover":
					m.deploy()
				case "a restart":
					m.restart()
				}
				time.Sleep(5 * time.Minute)
				for _, e := range empty {
					s.set(e.Name, func(a *Account) { a.Week = 100 })
				}
				m.settle()
				s.watch(m)
				s.mu.Lock()
				s.burn, s.five = 0.3, 5
				s.mu.Unlock()
				var all sync.WaitGroup
				for i := range 3 {
					c := m.chat(fmt.Sprintf("w%d-%d", n, i), opus)
					all.Go(func() {
						for end := time.Now().Add(3 * time.Hour); time.Now().Before(end); time.Sleep(5 * time.Minute) {
							c.until(time.Minute, 3)
						}
					})
				}
				all.Wait()
			})
			m.leaves()
			for _, e := range empty {
				used += len(e.Resets[0].Claimed)
			}
			if s.say("%s five minutes before three accounts read as spent: %d of their resets are used within three hours", change, used); used > 1 {
				s.judge.broke(resetOnceNeverLapses, "after %s: %d resets are used at once, and the last chats on their accounts were four hours ago", change, used)
			}
		}
	}},
	{"two-accounts-meet-their-limits-one-after-the-other", virtual, func(s *Stage) {
		// Each holds a reset that ends before its week rolls. Nobody looks at the usage page in between.
		for n, codex := range []bool{false, true} {
			kind, model := "Claude", opus
			if codex {
				kind, model = "Codex", gpt
			}
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			var both []*Account
			var chats []*Chat
			for i, rolls := range []time.Duration{60 * time.Hour, 50 * time.Hour} {
				a := &Account{Name: fmt.Sprintf("a%d-%d", n, i), Codex: codex, Week: 90, WeekRolls: time.Now().Add(rolls), Resets: []*Reset{{ID: fmt.Sprintf("week_reset_%d_%d", n, i), Ends: in(1.25)}}}
				m.hold(a)
				both, chats = append(both, a), append(chats, m.chat(fmt.Sprintf("s%d-%d", n, i), model))
				s.quietly(func() { chats[i].turn() })
				if chats[i].was != a.Name {
					m.stuck("a chat begins on %s", chats[i].was)
				}
			}
			time.Sleep(3 * time.Minute)
			for i, a := range both {
				s.set(a.Name, func(a *Account) { a.Week = 100 })
				s.quietly(func() { chats[i].until(15*time.Second, 8) })
				s.say("%s: %s is spent. Its reset is used %s times, and its chat is on %s", kind, a.Name, a.used(), chats[i].was)
				if a.used() != "1" || chats[i].was != a.Name {
					s.judge.broke(resetOnceNeverLapses, "%s is spent: its reset is used %s times, and its chat is on %s", a.Name, a.used(), chats[i].was)
				}
			}
		}
	}},
	{"accounts-that-run-out-in-the-same-second", virtual, func(s *Stage) { // one week is enough for their chats, so one reset is used
		for n, c := range []struct {
			words, model  string
			refused, lost int
		}{
			{"four of Claude", opus, 0, 0},
			{"four of Codex", gpt, 0, 0},
			{"four of Claude whose first claim is turned down", opus, 1, 0},
			{"four of Claude, where the answer to the claim gets lost,", opus, 0, 1},
			{"four of Codex, where the answer to the claim gets lost,", gpt, 0, 1},
		} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			var all []*Account
			for i := range 4 {
				all = append(all, &Account{Name: fmt.Sprintf("a%d-%d", n, i), Codex: c.model == gpt, Week: 95, WeekRolls: hours(100 + float64(i)), Resets: []*Reset{reset(fmt.Sprintf("week_reset_%d", i), 500)}})
			}
			m.hold(all...)
			s.mu.Lock()
			s.burn, s.five, s.refusedClaims, s.lostClaims = 0.01, 5, c.refused, c.lost
			s.mu.Unlock()
			var refused atomic.Int32
			s.quietly(func() {
				var chats []*Chat
				for i, a := range all {
					chats = append(chats, m.chat(fmt.Sprintf("m%d-s%d", n, i), c.model))
					chats[i].pin = a.Name
				}
				for range 6 {
					for _, chat := range chats {
						chat.turn()
					}
					time.Sleep(4 * time.Minute)
				}
				for i, a := range all {
					s.set(a.Name, func(a *Account) { a.Week = 100 })
					chats[i].pin = ""
				}
				for range 6 {
					var busy sync.WaitGroup
					for _, chat := range chats {
						busy.Go(func() {
							if chat.turn().Code != 200 {
								refused.Add(1)
							}
						})
					}
					busy.Wait()
					time.Sleep(4 * time.Minute)
				}
			})
			used := 0
			for _, a := range all {
				used += len(a.Resets[0].Claimed)
			}
			if used != 1 {
				s.judge.broke(resetOnceNeverLapses, "%s run out in the same second: %d resets are used, and one week is enough", c.words, used)
			}
			s.say("%s run out in the same second: resets used %d, %d of 24 turns refused", c.words, used, refused.Load())
			m.leaves()
		}
	}},
	{"a-short-pool-finds-all-its-accounts-empty", virtual, func(s *Stage) { s.shortPool(13, 0, 0) }},
	{"a-short-pool-is-empty-and-two-usage-pages-fail", virtual, func(s *Stage) { s.shortPool(4, 2, 0) }},
	{"a-short-pool-is-empty-and-its-usage-pages-take-six-seconds", virtual, func(s *Stage) { s.shortPool(13, 0, 6*time.Second) }},
	{"empty-accounts-hold-resets-and-nobody-looks", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 100, WeekRolls: hours(120), Resets: []*Reset{{ID: "week_reset_0", Ends: in(3)}}}, &Account{Name: "a2", Week: 30, WeekRolls: hours(130)})
		s.work(d, opus)
	}},
}

// shortPool has accounts with three busy chats each, which burn more than their weeks hold, run out between two turns. The
// daemon learns it from the usage pages, and then the pages of the first failing ones answer no more. Such a pool needs every
// week that it can get: the resets of all others are used in the same minute, and no chat is refused for want of them. It is
// known to be short by its history alone, so each account has to be read again and again however long its page takes.
func (s *Stage) shortPool(n, failing int, takes time.Duration) {
	m := s.lab.machine("mac")
	m.up()
	s.burn, s.five = 1, 5
	var all []*Account
	var chats []*Chat
	for i := range n {
		a := &Account{Name: fmt.Sprintf("a%02d", i), Week: 30, WeekRolls: hours(100 + float64(i)), SlowUsage: takes, Resets: []*Reset{reset(fmt.Sprintf("week_reset_%d", i), 500)}}
		all = append(all, a)
		for k := range 3 {
			chat := m.chat(fmt.Sprintf("s%d-%d", i, k), opus)
			chat.pin = a.Name
			chats = append(chats, chat)
		}
	}
	m.hold(all...)
	var refused atomic.Int32
	turns := func() {
		var busy sync.WaitGroup
		for _, chat := range chats {
			busy.Go(func() {
				if chat.turn().Code != 200 {
					refused.Add(1)
				}
			})
		}
		busy.Wait()
	}
	var empty time.Time
	s.quietly(func() {
		for range 15 {
			turns()
			time.Sleep(5 * time.Minute)
		}
		s.mu.Lock()
		s.burn = 0.05
		s.mu.Unlock()
		for _, a := range all {
			s.set(a.Name, func(a *Account) { a.Week = 100 })
		}
		empty = time.Now()
		refused.Store(0)
		m.settle()
		for _, a := range all[:failing] {
			s.set(a.Name, func(a *Account) { a.NoUsage = true })
		}
		for _, chat := range chats {
			chat.pin = ""
		}
		time.Sleep(90 * time.Second)
		for range 5 {
			turns()
			time.Sleep(2 * time.Minute)
		}
	})
	soon, within, words := 0, time.Minute, "in the first minute"
	if takes > 0 {
		within, words = 2*time.Minute, "in the first two minutes"
	}
	for _, a := range all {
		if c := a.Resets[0].Claimed; len(c) == 1 && c[0].Sub(empty) < within {
			soon++
		}
	}
	if soon != n-failing || refused.Load() > 0 {
		s.judge.broke(resetOnceNeverLapses, "%d accounts of a short pool are empty: %d resets are used %s, and %d turns are refused", n, soon, words, refused.Load())
	}
	s.say("%d accounts of a short pool are empty, and the usage pages of %d fail: %d resets used %s, %d of %d turns refused", n, failing, soon, words, refused.Load(), 5*len(chats))
}

// knowsTheResetOf asks the daemon, as a status line does, whether it knows the reset of an account: 1 or 0.
func (m *Machine) knowsTheResetOf(a *Account) int {
	var rows []struct {
		ID     string
		Resets []struct{ Expiry string }
	}
	_, body := m.call("GET", "/_subrouter/usage-status", nil)
	_ = json.Unmarshal(body, &rows)
	for _, r := range rows {
		if r.ID == a.Name && len(r.Resets) > 0 && r.Resets[0].Expiry == "read" {
			return 1
		}
	}
	return 0
}

// waited says what the logs of these machines have of claims that waited for a page.
func (s *Stage) waited(machines ...*Machine) {
	for _, m := range machines {
		log, _ := os.ReadFile(m.log.Name())
		for _, line := range strings.Split(string(log), "\n") {
			if _, said, ok := strings.Cut(line, " level="); ok && strings.Contains(said, `msg="saved resets: `) && strings.Contains(said, " waited=") {
				s.say("  the log of %s: %s", m.name, said)
			}
		}
	}
}

// watch reads the usage page every minute, as another machine, a status line or an open board does, and holds it against what
// the providers said.
func (s *Stage) watch(m *Machine) {
	go func() {
		for looked := false; m.gone.IsZero(); looked = true {
			if rows := m.page(); len(rows) > 0 && looked { // the first look gets what somebody asked for long ago
				m.shows(rows, time.Now())
				m.knowsItsChats(rows, time.Now())
			}
			time.Sleep(time.Minute)
		}
	}()
}

// work has three chats use up about a tenth of a week in an hour for twelve hours, so that the daemon sees a pool in need.
func (s *Stage) work(d Daemon, model string) {
	s.burn, s.five = 0.3, 5
	s.quietly(func() {
		var all sync.WaitGroup
		for i := range 3 {
			c := d.chat(fmt.Sprintf("w%d", i), model)
			all.Go(func() {
				for end := time.Now().Add(12 * time.Hour); time.Now().Before(end); time.Sleep(5 * time.Minute) {
					c.until(time.Minute, 3)
				}
			})
		}
		all.Wait()
	})
	for _, a := range s.accounts {
		for _, r := range a.Resets {
			s.say("%s of %s was claimed %d times", r.ID, a.Name, len(r.Claimed))
		}
	}
}

// lapsed breaks the promise for every saved reset that ran out unused.
func (w *World) lapsed() {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.accounts {
		for _, r := range a.Resets {
			if len(r.Claimed) == 0 && now.After(r.Ends) && !a.Dead && r.used >= 2 { // else nobody could claim it, or it would have added nothing
				w.judge.broke(resetOnceNeverLapses, "%s of %s ran out unused, with %.0f%% of what it gives back used then", r.ID, a.Name, r.used)
			}
		}
	}
}
