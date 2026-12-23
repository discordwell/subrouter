//go:build edge

package edge

import (
	"fmt"
	"strings"
	"time"
)

// Found on 2026-12-23: the answer to a claim by hand got lost, the command said that a retry sends the same request again, and
// the retry used the account's next reset, on a week of which nothing was used.
var sentTwice = []Scenario{
	{"he-sends-a-claim-again-whose-answer-was-lost", virtual, func(s *Stage) {
		lost := []ClaimAnswer{{Lost: true}}
		s.byHand([]hand{
			{words: "at once", commands: "a; a", hold: &Account{Week: 100, NextClaims: lost}},
			{words: "a quarter of an hour later", commands: "a; wait; a", hold: &Account{Week: 100, NextClaims: lost}},
			{words: "after a restart of the daemon", commands: "a; restart; a", hold: &Account{Week: 100, NextClaims: lost}},
			{words: "at once, and Anthropic had answered 500 though it was used", commands: "a; a", hold: &Account{Week: 100, NextClaims: []ClaimAnswer{{Status: 500, Lost: true}}}},
			{words: "at once, and the usage page shows the old figures for five minutes", commands: "a; a", hold: &Account{Week: 100, NextClaims: lost, Behind: 5 * time.Minute}},
			{words: "at once, for Codex", commands: "a; a", hold: &Account{Week: 100, Codex: true, NextClaims: lost}},
			{words: "a quarter of an hour later, for Codex", commands: "a; wait; a", hold: &Account{Week: 100, Codex: true, NextClaims: lost}},
		})
	}},
	{"he-and-the-daemon-use-a-reset-at-once", virtual, func(s *Stage) {
		s.World.byHand = true
		for n, codex := range []bool{false, true} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			a := &Account{Name: fmt.Sprintf("a%d", n), Codex: codex, Week: 99, WeekRolls: hours(100), NextClaims: []ClaimAnswer{{Slow: 10 * time.Second}}, Resets: []*Reset{reset("reset_0", 60), reset("reset_1", 80)}}
			m.hold(a)
			c := m.chat("s"+a.Name, map[bool]string{false: opus, true: gpt}[codex])
			c.turn()
			s.set(a.Name, func(a *Account) { a.Week = 100 })
			args := []string{map[bool]string{false: "claude", true: "codex"}[codex], "reset", m.inside(a)}
			go c.turn()
			time.Sleep(2 * time.Second)
			said, err := m.tries(args...)
			s.say("he sends sr %s while the daemon waits for the answer to its own claim: %v %s", strings.Join(args, " "), err, said)
			time.Sleep(20 * time.Second)
			if s.say("used %s", a.used()); a.used() != "1 0" {
				s.judge.broke(resetOnceNeverLapses, "he and the daemon use a reset of %s at once: used %s, and not 1 0", a.Name, a.used())
			}
		}
	}},
}
