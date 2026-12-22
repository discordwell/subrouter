//go:build edge

package edge

import (
	"fmt"
	"sync"
	"time"
)

func in(days float64) time.Time { return time.Now().Add(time.Duration(days * float64(day))) }

var claims = []Scenario{
	{"a-reset-is-claimed-at-the-wall", both, func(s *Stage) {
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
		s.set("a1", func(a *Account) { a.Week, a.ShyAfterClaim = 100, true })
		c.until(10*time.Second, 5)
		s.say("the usage page refuses every question after the claim")
		for range 3 {
			c.turn()
			time.Sleep(time.Minute)
		}
	}},
	{"a-reset-in-its-last-hour", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 60, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", Ends: in(0.2)}}}, &Account{Name: "a2", Week: 60, WeekRolls: hours(50)})
		c := d.chat("s1", opus)
		for range 12 {
			c.turn()
			time.Sleep(30 * time.Minute)
		}
		s.lapsed()
	}},
	{"a-reset-that-needs-a-limit-in-its-last-hour", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 60, WeekRolls: hours(100), Resets: []*Reset{{ID: "week_reset_0", NeedsLimit: true, Ends: in(0.2)}}})
		c := d.chat("s1", opus)
		for range 12 {
			c.turn()
			time.Sleep(30 * time.Minute)
		}
		s.lapsed()
	}},
	{"a-reset-before-a-free-week", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 40, WeekRolls: hours(20), Resets: []*Reset{{ID: "week_reset_0", Ends: in(6)}}}, &Account{Name: "a2", Week: 90, WeekRolls: hours(150)})
		s.watch(d)
		s.generous = true // a week that comes back in hours is worth more than a reset that lasts for days (the owner, 2026-11-24)
		s.work(d, opus)
	}},
	{"two-codex-credits", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "c1", Codex: true, Week: 30, WeekRolls: hours(100), Resets: []*Reset{{ID: "credit_that_lasts", Ends: in(25)}, {ID: "credit_that_ends_soon", Ends: in(2)}}})
		s.watch(d)
		s.work(d, gpt)
	}},
	{"empty-accounts-hold-resets", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 100, WeekRolls: hours(120), Resets: []*Reset{{ID: "week_reset_0", Ends: in(3)}}}, &Account{Name: "a2", Week: 30, WeekRolls: hours(130)})
		s.watch(d)
		s.work(d, opus)
	}},
	{"empty-accounts-hold-resets-and-nobody-looks", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(&Account{Name: "a1", Week: 100, WeekRolls: hours(120), Resets: []*Reset{{ID: "week_reset_0", Ends: in(3)}}}, &Account{Name: "a2", Week: 30, WeekRolls: hours(130)})
		s.work(d, opus)
	}},
}

// watch reads the usage page every minute, as another machine, a status line or an open board does.
func (s *Stage) watch(d Daemon) {
	go func() {
		for {
			d.call("GET", "/_subrouter/usage-status", nil)
			time.Sleep(time.Minute)
		}
	}()
}

// work has three chats use up about a tenth of a week in an hour for twelve hours, so that the daemon sees a pool in need.
func (s *Stage) work(d Daemon, model string) {
	s.burn, s.five = 0.3, 5
	refused := 0
	s.quietly(func() {
		var all sync.WaitGroup
		for i := range 3 {
			c := d.chat(fmt.Sprintf("w%d", i), model)
			all.Go(func() {
				for end := time.Now().Add(12 * time.Hour); time.Now().Before(end); time.Sleep(5 * time.Minute) {
					if c.until(time.Minute, 3).Code != 200 {
						refused++
					}
				}
			})
		}
		all.Wait()
	})
	saved := ""
	for _, a := range s.accounts {
		for _, r := range a.Resets {
			s.say("%s of %s was claimed %d times", r.ID, a.Name, len(r.Claimed))
			if len(r.Claimed) == 0 {
				saved = r.ID
			}
		}
	}
	if refused > 12 && saved != "" && !s.generous {
		s.judge.broke(servedWhileAnyoneCan, "chats were refused for hours while %s was saved for them", saved)
	}
}

// lapsed breaks the promise for every saved reset that ran out unused.
func (w *World) lapsed() {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.accounts {
		for _, r := range a.Resets {
			if len(r.Claimed) == 0 && now.After(r.Ends) && !a.Dead && a.Week >= 2 { // else nobody could claim it, or it would add nothing
				w.judge.broke(resetOnceNeverLapses, "%s of %s ran out unused, with %.0f%% of its week used", r.ID, a.Name, a.Week)
			}
		}
	}
}
