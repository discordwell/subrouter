//go:build edge

package edge

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// goes has a machine run another version from its next start or deploy on.
func (m *Machine) goes(old bool) *Machine {
	m.old = old
	return m
}

func exists(file string) bool { _, err := os.Stat(file); return err == nil }

// another is the version that a machine of a world has after its next start, when the worlds are played with -old: the
// fleet begins on the older one, and each machine that is replaced goes to the other, forth and back.
func (m *Machine) another() {
	if *old {
		m.old = !m.old
	}
}

// versions says which version each machine runs, for a failure in a world that is played with -old.
func (c *Chat) versions() string {
	if !*old || c.from == nil {
		return ""
	}
	var all []string
	for _, m := range c.from.lab.machines {
		all = append(all, m.name+" "+map[bool]string{true: "OLD", false: "new"}[m.old])
	}
	return "[" + strings.Join(all, ", ") + "] "
}

var old = flag.Bool("old", false, "the worlds begin on the version of EDGE_OLD, and each replacement changes the version")

var updating = []Scenario{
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
		mac.goes(true).deploy()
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
		mac.goes(false).deploy()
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
		mac, one, two := s.lab.machine("mac").goes(true), s.lab.machine("one").goes(true).box(), s.lab.machine("two").goes(true).box()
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
			old  bool
			what string
		}{{one, false, "box one is updated"}, {two, false, "box two is updated"}, {mac, false, "the laptop is updated"},
			{mac, true, "the laptop goes back"}, {one, true, "box one goes back"}, {mac, false, "the laptop is updated again"}, {one, false, "box one is updated again"}} {
			time.Sleep(25 * time.Minute)
			copied := func() bool { return exists(filepath.Join(step.who.home, ".subrouter/codex/claude.json.last")) }
			before := copied()
			step.who.goes(step.old).deploy()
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
