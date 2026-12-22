//go:build edge

package edge

import (
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	older "github.com/discordwell/subrouter/internal/edge/older/program"
	third "github.com/discordwell/subrouter/internal/edge/third/program"
)

// goes has a machine run another version from its next start or deploy on.
func (m *Machine) goes(version int) *Machine {
	m.release = version
	return m
}

var versionNames = []string{"this version", older.Commit, third.Commit}

func exists(file string) bool { _, err := os.Stat(file); return err == nil }

// another is the version that a machine of a world has after its next start, when the worlds are played with -old: the
// fleet begins on the older one, and each machine that is replaced goes to the other, forth and back.
func (m *Machine) another() {
	if *old {
		m.release = 1 - m.release
	}
}

// versions is which version each machine runs, for a failure in a world that is played with -old.
func (l *Lab) versions() string {
	if !*old {
		return ""
	}
	var all []string
	for _, m := range l.machines {
		all = append(all, m.name+" "+[]string{"new", "OLD", "THIRD"}[m.release])
	}
	return "[" + strings.Join(all, ", ") + "] "
}

var old = flag.Bool("old", false, "the worlds begin on the version of EDGE_OLD, and each replacement changes the version")

// three is whether a story that needs three versions has them.
func (s *Stage) three() bool {
	if third.Commit == "" {
		s.say("(it needs a third version: EDGE_OLD=<commit>,<commit>)")
	}
	return third.Commit != ""
}

var updating = []Scenario{
	{"a-fleet-of-three-versions", updates, func(s *Stage) {
		if !s.three() {
			return
		}
		mac, one, two := s.lab.machine("mac").goes(2), s.lab.machine("one").goes(1).box(), s.lab.machine("two").goes(0).box()
		all := map[*Machine][]*Account{
			mac: {disliked("m1"), {Name: "mx", Codex: true, Week: 40, WeekRolls: hours(150)}},
			one: {liked("b1"), {Name: "bx", Codex: true, Week: 20, WeekRolls: hours(60)}},
			two: {{Name: "c1", Week: 35, WeekRolls: hours(30)}, {Name: "cx", Codex: true, Week: 30, WeekRolls: hours(80)}},
		}
		for _, m := range []*Machine{mac, one, two} {
			m.up()
			for _, a := range all[m] {
				a.LoginFor = 100 * time.Minute
			}
			m.hold(all[m]...)
		}
		mac.knows(one, two)
		one.knows(two)
		two.knows(one)
		var chats []*Chat
		for i, model := range []string{opus, fable, gpt, haiku, opus, opus, gpt} {
			chats = append(chats, mac.chat(fmt.Sprintf("s%d", i), model))
		}
		work := func(what string, rounds int) {
			homes := map[string]bool{}
			s.quietly(func() {
				for range rounds {
					for _, c := range chats {
						c.sent(rand.New(rand.NewPCG(1, 1)), false, false)
						homes[c.name+" on "+c.was] = true
					}
					time.Sleep(17 * time.Minute)
				}
			})
			s.say("%s: %s", what, strings.Join(slices.Sorted(maps.Keys(homes)), ", "))
		}
		work("the laptop on "+versionNames[2]+", box one on "+versionNames[1]+", box two on this version, for eight hours", 28)
		s.set("b1", func(a *Account) { a.Five, a.FiveRolls = 100, hours(2) })
		s.set("cx", func(a *Account) { a.Five, a.FiveRolls = 100, hours(2) })
		work("an account on each box meets its limit", 12)
		one.goes(0).deploy()
		work("box one is updated too", 4)
		mac.goes(0).deploy()
		work("and the laptop", 4)
		for _, m := range []*Machine{mac, one, two} {
			for _, a := range all[m] {
				s.say("%s goes by %s login", a.Name, m.goesBy(a))
			}
		}
	}},
	{"fifty-chats-and-an-update", updates, func(s *Stage) {
		mac, one := s.lab.machine("mac").goes(1), s.lab.machine("one").goes(1).box()
		mac.up()
		one.up()
		mac.hold(&Account{Name: "m1", Week: 100, WeekRolls: hours(90)})
		var theirs []*Account
		for i := range 10 { // each runs six turns at once
			theirs = append(theirs, &Account{Name: fmt.Sprintf("b%d", i+1), Week: 20, WeekRolls: hours(float64(30 + 9*i))})
		}
		one.hold(theirs...)
		mac.knows(one)
		rented := s.lab.rented("rented", one)
		s.fault = func(turn string, try int) Answer {
			x := drawn(7, turn, try)
			return Answer{Slow: time.Duration(1+6*x) * time.Second, Drips: time.Duration(500+2500*x) * time.Millisecond}
		}
		for _, from := range []*Machine{mac, rented, one} {
			{
				one.goes(1).restart() // it begins on the older version each time
				time.Sleep(2 * time.Minute)
				var all sync.WaitGroup
				var mu sync.Mutex
				said := map[string]int{}
				updated := time.Now().Add(3 * time.Minute)
				s.quietly(func() {
					for i := range 50 {
						c, own := from.chat(fmt.Sprintf("%s-%d", from.name, i), opus), rand.New(rand.NewPCG(uint64(i), 9))
						c.aside = true // in such a crowd accounts lend turns to each other, and that is not what is counted here
						all.Go(func() {
							time.Sleep(time.Duration(own.IntN(90000)) * time.Millisecond)
							for time.Now().Before(updated.Add(3 * time.Minute)) {
								began := time.Now()
								a := c.turn()
								mu.Lock()
								switch {
								case began.After(updated.Add(time.Minute)) || time.Now().Before(updated):
								case a.Code == 200 && a.Whole:
									said["whole"]++
								case a.Code == 200:
									said["cut in the middle"]++
								case a.Code == 0:
									said["no answer"]++
								default:
									said[a.said()]++
								}
								mu.Unlock()
								time.Sleep(time.Duration(1000+own.IntN(20000)) * time.Millisecond)
							}
						})
					}
					time.Sleep(time.Until(updated))
					one.goes(0).deploy()
					all.Wait()
				})
				s.say("50 chats on %s, whose box is updated from %s. The turns that ran then or began within a minute: %v", from.name, versionNames[1], said)
			}
		}
	}},
	{"what-the-older-version-does-in-between", updates, func(s *Stage) {
		// The newer version keeps files that the older one does not know. It goes back for a while, and changes what they say.
		mac := s.lab.machine("mac")
		mac.up()
		harbor, copper := liked("harbor"), &Account{Name: "copper", Codex: true, Week: 40}
		harbor.LoginFor, copper.LoginFor = 100*time.Minute, 100*time.Minute
		mac.hold(harbor, disliked("meadow"), copper)
		c, x := mac.chat("s1", opus), mac.chat("x1", gpt)
		c.turn()
		x.turn()
		mac.goes(1).deploy()
		s.say("the laptop goes back to the older version. There meadow is removed, lantern signs in, and every login is renewed")
		s.say("%s", mac.says("claude", "remove", "meadow"))
		lantern := &Account{Name: "lantern", Week: 20, WeekRolls: hours(30)}
		s.mu.Lock()
		s.add(lantern)
		lantern.machine = mac.id
		s.mu.Unlock()
		s.say("he runs %s", mac.runs("claude addr lantern --new", true))
		time.Sleep(2 * time.Hour)
		c.turn()
		x.turn()
		mac.goes(0).deploy()
		s.say("then it is updated again")
		c.turn()
		x.turn()
		for _, a := range []*Account{harbor, lantern, copper} {
			s.say("%s goes by %s login", a.Name, mac.goesBy(a))
		}
		time.Sleep(time.Minute)
		list := filepath.Join(mac.home, ".subrouter/codex/claude.json")
		text := must1(os.ReadFile(list))
		must(os.WriteFile(list, text[:len(text)/2], 0o600))
		time.Sleep(12 * time.Minute)
		s.say("the list of profiles is torn, and its copy says what the older version did: %v", mac.goesBy(lantern) == "the new" && mac.goesBy(&Account{Name: "meadow"}) == "no")
		c.turn()
	}},
	{"an-update-and-back", updates, func(s *Stage) {
		mac, one, two := s.lab.machine("mac").goes(1), s.lab.machine("one").goes(1).box(), s.lab.machine("two").goes(1).box()
		all := map[*Machine][]*Account{
			mac: {disliked("m1"), {Name: "mx", Codex: true, Week: 40, WeekRolls: hours(150)}},
			one: {liked("b1"), {Name: "bx", Codex: true, Week: 20, WeekRolls: hours(60)}},
			two: {{Name: "c1", Week: 45, WeekRolls: hours(90)}},
		}
		for _, m := range []*Machine{mac, one, two} {
			m.up()
			for _, a := range all[m] {
				a.LoginFor = 100 * time.Minute
			}
			m.hold(all[m]...)
		}
		mac.knows(one, two)
		var chats []*Chat
		for i, model := range []string{opus, fable, gpt, haiku, opus} {
			chats = append(chats, mac.chat(fmt.Sprintf("s%d", i), model))
		}
		all5 := func() {
			for _, c := range chats {
				c.turn()
			}
		}
		all5()
		for _, step := range []struct {
			who  *Machine
			on   int
			what string
		}{{one, 0, "box one is updated"}, {two, 0, "box two is updated"}, {mac, 0, "the laptop is updated"},
			{mac, 1, "the laptop goes back"}, {one, 1, "box one goes back"}, {mac, 0, "the laptop is updated again"}, {one, 0, "box one is updated again"}} {
			time.Sleep(25 * time.Minute)
			copied := func() bool { return exists(filepath.Join(step.who.home, ".subrouter/codex/claude.json.last")) }
			before := copied()
			step.who.goes(step.on).deploy()
			s.say("%s. The copy of the list of profiles, which only the newer version writes, was there: %v, is there: %v", step.what, before, copied())
			all5()
			time.Sleep(6 * time.Minute)
			all5()
		}
		for _, m := range []*Machine{mac, one, two} {
			for _, a := range all[m] {
				s.say("%s goes by %s login", a.Name, m.goesBy(a))
			}
		}
	}},
}
