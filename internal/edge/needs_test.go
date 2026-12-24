//go:build edge

package edge

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

var needLine = regexp.MustCompile(`(?m)^(?:SUBROUTER_CODEX_SERVER=\S+ sr |sr |wait until |a saved reset ).*$`)

// asks are the last lines of sr status, which say what only a person can do.
func (m *Machine) asks() []string { return needLine.FindAllString(m.says("status"), -1) }

// types is a person who types the command of such a line as it stands. who signs in if a browser opens.
func (m *Machine) types(line, who string) string {
	m.has("claude")
	m.has("codex")
	m.signing = who
	do, _, _ := strings.Cut(line, ": ")
	if _, command, found := strings.Cut(do, " with "); found {
		do = command
	}
	var all []string
	for command := range strings.SplitSeq(do, " && ") {
		words := strings.Fields(command)
		name, value, set := strings.Cut(words[0], "=")
		if set {
			m.env[name], words = value, words[1:]
		}
		said, err := m.tries(words[1:]...)
		delete(m.env, name)
		m.notes("somebody types %q, and it says %q, %v", command, said, err)
		if all = append(all, command); err != nil {
			return strings.Join(append(all, "which fails: "+err.Error()), ", ")
		}
	}
	return strings.Join(all, ", ")
}

var clocks = regexp.MustCompile(`(?:\w{3} \d+ \w{3} )?\d\d:\d\d`)

// says at the end of a story what stands there now, without its times.
func (s *Stage) stands(m *Machine) []string {
	lines := m.asks()
	for _, line := range lines {
		s.say("there stands %q", clocks.ReplaceAllString(line, "TIME"))
	}
	if lines == nil {
		s.say("nothing stands there")
	}
	return lines
}

var needs = []Scenario{
	// The line about a reset that is lost is typed as it stands: twice, since every open chat shows it, or once it is too late.
	{"a-saved-reset-is-about-to-be-lost", virtual, func(s *Stage) {
		s.World.byHand = true
		for i, h := range []struct {
			words, uses  string
			codex, onBox bool
			resets       []*Reset
			late         time.Duration
		}{
			{"one for Fable ends in ten minutes, and the next one is good for a month", "1 0", false, false, []*Reset{{ID: "fable_0", Fable: true}, {ID: "week_0"}}, 0},
			{"the same, and he types it a quarter of an hour later", "0 0", false, false, []*Reset{{ID: "fable_0", Fable: true}, {ID: "week_0"}}, 15 * time.Minute},
			{"one for Fable ends in ten minutes, and Anthropic uses the one that is good for a month first", "0 0", false, false, []*Reset{{ID: "week_0"}, {ID: "fable_0", Fable: true}}, 0},
			{"a credit of Codex ends in ten minutes, and the next one is good for a month", "1 0", true, false, []*Reset{{ID: "credit_0"}, {ID: "credit_1"}}, 0},
			{"the account is on a box", "1 0", false, true, []*Reset{{ID: "week_0"}, {ID: "week_1"}}, 0},
		} {
			mac := s.lab.machine(fmt.Sprintf("mac%d", i), "SUBROUTER_AUTO_RESET=")
			mac.up()
			holder := mac
			if h.onBox {
				holder = s.lab.machine("box", "SUBROUTER_AUTO_RESET=", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()
				holder.up()
				mac.servedBy(false, true, holder)
				mac.knows(holder)
			}
			for _, r := range h.resets {
				r.Ends = in(29)
			}
			ending := h.resets[0]
			if h.uses == "0 0" && h.late == 0 {
				ending = h.resets[1]
			}
			ending.Ends = time.Now().Add(10 * time.Minute)
			a := &Account{Name: fmt.Sprintf("a%d", i), Codex: h.codex, Week: 93, Fable: 60, WeekRolls: hours(100), Resets: h.resets}
			holder.hold(a)
			time.Sleep(time.Minute)
			s.say("%s", h.words)
			for _, line := range s.stands(mac) {
				time.Sleep(h.late)
				if strings.HasPrefix(line, "sr ") {
					s.say("he types %s", mac.types(line, ""))
					time.Sleep(6 * time.Minute)
					s.say("and once more: %s", mac.types(line, ""))
				}
			}
			s.stands(mac)
			if got := a.used(); got != h.uses {
				s.judge.broke(resetOnceNeverLapses, "%s: used %s, and not %s", h.words, got, h.uses)
			}
			mac.leaves()
			if h.onBox {
				holder.leaves()
			}
		}
	}},
	// The provider refuses a login in the middle of a turn. The line stands there at once, and what it says is all that it takes,
	// at the laptop, also for an account of a box.
	{"he-signs-in-as-the-last-line-says", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac"), s.lab.machine("box", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()
		mac.up()
		box.up()
		meadow := &Account{Name: "meadow", Week: 30, WeekRolls: hours(40)}
		mac.hold(liked("harbor"), &Account{Name: "copper", Codex: true, Week: 40})
		box.hold(meadow, &Account{Name: "tin", Codex: true, Week: 40})
		mac.servedBy(false, true, box)
		mac.knows(box)
		for _, dies := range []struct {
			name, model string
			on          *Machine
		}{{"harbor", opus, mac}, {"copper", gpt, mac}, {"meadow", opus, box}, {"tin", gpt, box}} {
			s.set(dies.name, func(a *Account) { a.Dead = true })
			s.say("the login of %s ends", dies.name)
			c := mac.chat("s-"+dies.name, dies.model)
			c.pin = dies.on.inside(s.account(dies.name))
			c.turn()
			time.Sleep(time.Minute)
			for _, line := range s.stands(mac) {
				s.say("he types %s", mac.types(line, dies.name))
			}
			c.turn()
			time.Sleep(time.Minute)
			s.stands(mac)
		}
		s.say("a one-year token takes the place of the login of meadow, and runs out")
		s.set("meadow", func(a *Account) {
			a.Setup = "sk-ant-oat01-" + strings.Repeat("meadow", 8)
			a.issue(time.Now())
			a.refresh, a.ends, a.expires = "", time.Time{}, time.Now().Add(time.Hour)
		})
		box.write(meadow, "max")
		time.Sleep(2 * time.Hour)
		for _, line := range s.stands(mac) {
			s.say("he types %s", mac.types(line, "meadow"))
		}
		c := mac.chat("s-token", opus)
		c.pin = "meadow"
		c.turn()
		time.Sleep(time.Minute)
		s.stands(mac)
	}},
	// Nobody signs in for hours and weeks. The line stays, and the login that ends next comes before the one that was given up.
	{"a-login-is-refused-and-nobody-signs-in", virtual, func(s *Stage) {
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(liked("harbor"), &Account{Name: "copper", Codex: true, Week: 40})
		ends := func(name, model string) {
			s.set(name, func(a *Account) { a.Dead = true })
			s.say("the login of %s ends", name)
			s.quietly(func() { mac.chat("s-"+name, model).turn() })
		}
		ends("harbor", opus)
		for _, later := range []time.Duration{2 * time.Hour, time.Minute, 6 * time.Hour} { // nobody has looked before the first
			time.Sleep(later)
			_, page := mac.call("GET", "/_subrouter/peers/usage-status?snapshot=1", nil)
			s.say("a chat that only stands open is told: %v", strings.Contains(string(page), "sr claude addr harbor"))
			s.stands(mac)
		}
		ends("copper", gpt)
		time.Sleep(time.Minute)
		s.stands(mac)
		mac.hold(liked("meadow"))
		mac.runs("claude addr meadow", true)
		time.Sleep(24 * day)
		s.say("24 days later")
		s.stands(mac)
		mac.hold(&Account{Name: "tin", Codex: true, Week: 40})
		ends("tin", gpt)
		time.Sleep(3 * time.Hour)
		s.stands(mac)
	}},
	// Nobody has a week left. He may wait, or do what stands there, and then somebody has.
	{"every-account-is-nearly-empty", virtual, func(s *Stage) {
		s.World.byHand = true
		for i, h := range []struct {
			words string
			codex bool
			held  []*Reset
			keeps string
		}{
			{"two accounts have 3% of their week left", false, nil, ""},
			{"the same of Codex", true, nil, ""},
			{"the third has 40%, which its owner keeps", false, nil, "0.5"},
			{"nobody may use the reset that one of them has", false, []*Reset{{ID: "week_0", Ends: in(20)}}, ""},
		} {
			one, two, three := fmt.Sprintf("one%d", i), fmt.Sprintf("two%d", i), fmt.Sprintf("three%d", i)
			m := s.lab.machine(fmt.Sprintf("m%d", i), "SUBROUTER_AUTO_RESET=")
			if h.keeps != "" {
				m.env["SUBROUTER_RESERVED_ACCOUNTS"] = three + "=" + h.keeps
			}
			m.up()
			m.hold(&Account{Name: one, Codex: h.codex, Week: 97, WeekRolls: hours(90), Resets: h.held}, &Account{Name: two, Codex: h.codex, Week: 97, WeekRolls: hours(70)})
			if h.keeps != "" {
				m.hold(&Account{Name: three, Week: 60, WeekRolls: hours(80)})
			}
			fresh := &Account{Name: "new" + fmt.Sprint(i), Codex: h.codex, Week: 1, WeekRolls: hours(160)}
			s.mu.Lock()
			s.add(fresh)
			fresh.machine = m.id
			s.mu.Unlock()
			s.say("%s", h.words)
			for _, line := range s.stands(m) {
				s.say("he types %s", m.types(line, fresh.Name))
			}
			time.Sleep(time.Minute)
			s.stands(m)
			m.chat("s"+one, map[bool]string{false: opus, true: gpt}[h.codex]).turn()
			m.leaves()
		}
	}},
}
