//go:build edge

package edge

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// crossed is how many bytes machines send each other while something plays.
func (s *Stage) crossed(play func()) int64 {
	n := s.lab.net
	n.mu.Lock()
	before := n.between
	n.mu.Unlock()
	play()
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.between - before
}

// thin is a laptop on the line of a hotel, which carries 0.7 MB in a second, and a box whose account every chat likes best.
func (s *Stage) thin() (mac, box *Machine) { return s.thinBetween(0, 0) }

// thinBetween has each of the two on a version of its own. A second pair has other names.
func (s *Stage) thinBetween(versionOfMac, versionOfBox int) (mac, box *Machine) {
	too := strings.Repeat("-too", len(s.lab.machines)/2)
	name := func(of string) string { return of + too }
	mac = s.lab.machine(name("mac")).goes(versionOfMac)
	box = s.lab.machine(name("box")).goes(versionOfBox).box()
	s.lab.closed(Trouble{From: mac.id, To: box.name, Slow: 1400 * time.Microsecond}, 100*time.Hour)
	mac.up()
	box.up()
	mac.hold(disliked(name("m1")))
	box.hold(liked(name("b1")))
	mac.knows(box)
	return mac, box
}

// goesAgain sends the whole chat, and says how much of it crossed and how long that took.
func (s *Stage) goesAgain(c *Chat, what string, most int64) {
	var a Answered
	n := s.crossed(func() { a = c.turn() })
	good := a.Code == 200 && n <= most && a.Took < time.Duration(2+most*3/2/1e6)*time.Second
	if s.say("%s: at most %d KB cross, and it takes no longer than they need: %v", what, most/1000, good); !good {
		s.judge.broke(outageWaitedOut, "%s: %d bytes crossed, status %d after %v", what, n, a.Code, a.Took)
	}
}

const longChat = 4 << 20 // of pictures, which cross at three quarters

// claudeCode is the headers of Claude Code 2.1.354 on a token.
var claudeCode = []string{"User-Agent", "claude-cli/2.1.354 (external, cli)", "Anthropic-Beta", "claude-code-20250219,context-1m-2025-08-07", "X-App", "cli",
	"X-Stainless-Lang", "js", "X-Stainless-Retry-Count", "0", "Accept", "application/json", "Anthropic-Dangerous-Direct-Browser-Access", "true"}

var pausing = []Scenario{
	{"a-long-chat-pauses", virtual, func(s *Stage) {
		mac, box := s.thin()
		c, other := mac.chat("s1", opus), mac.chat("s2", opus)
		c.sees(longChat)
		s.goesAgain(c, "the first time", 3_400_000)
		for range 2 {
			time.Sleep(10 * time.Minute)
			s.goesAgain(c, "after ten minutes", 200_000)
		}
		other.past = c.past
		s.goesAgain(other, "a second agent with the same beginning", 200_000)
		time.Sleep(10 * time.Minute)
		c.sees(1 << 20)
		s.goesAgain(c, "it has seen one picture more", 1_100_000)
		time.Sleep(10 * time.Minute)
		c.past = c.past[1:]
		s.goesAgain(c, "the oldest one is dropped", 200_000)
		s.quietly(func() { time.Sleep(61 * time.Minute) })
		var health struct {
			Bodies struct {
				Later int64 `json:"for_later_bytes"`
			} `json:"request_bodies"`
		}
		_, page := box.call("GET", "/_subrouter/health", nil)
		must(json.Unmarshal(page, &health))
		s.say("an hour later the box keeps %d bytes", health.Bodies.Later)
		s.goesAgain(c, "so all of it goes", 1_200_000)
		c = s.lab.rented("rented", box).chat("s3", opus)
		c.sees(longChat)
		s.goesAgain(c, "from a rented machine, the first time", 3_400_000)
		time.Sleep(10 * time.Minute)
		s.goesAgain(c, "after ten minutes", 200_000)
	}},
	{"the-line-breaks-in-a-long-send", virtual, func(s *Stage) {
		mac, _ := s.thin()
		c := mac.chat("s1", opus)
		c.turn()
		for _, silent := range []bool{false, true} {
			time.Sleep(10 * time.Minute)
			c.past = nil
			c.sees(longChat)
			for _, at := range []time.Duration{1500 * time.Millisecond, 3 * time.Second} {
				time.AfterFunc(at, func() { s.lab.lose(mac, "box", silent) })
			}
			began := time.Now()
			a := c.turn()
			s.say("the line broke twice under it, in silence: %v. Its agent waited no longer than for two whole sends: %v", silent, a.Code == 200 && time.Since(began) < 25*time.Second)
		}
	}},
	{"an-update-while-a-long-chat-comes", virtual, func(s *Stage) {
		mac, box := s.thin()
		c := mac.chat("s1", opus)
		c.sees(longChat)
		c.turn()
		time.Sleep(10 * time.Minute)
		c.past = nil
		c.sees(longChat)
		time.AfterFunc(2*time.Second, box.deploy)
		s.goesAgain(c, "the box is updated while the chat comes", 3_600_000)
		time.Sleep(10 * time.Minute)
		s.goesAgain(c, "the new process has nothing of it yet", 3_600_000)
		time.Sleep(10 * time.Minute)
		s.goesAgain(c, "and then it has", 200_000)
		time.Sleep(10 * time.Minute)
		c.past = nil
		c.sees(longChat)
		time.AfterFunc(2*time.Second, box.restart)
		s.say("the box is restarted while the chat comes, and what came is lost with it")
		c.until(5*time.Second, 5)
	}},
	{"an-update-while-a-long-chat-goes-out", virtual, func(s *Stage) {
		// On 2026-12-27 and 28 the laptop was updated three times while a chat of 38 to 54 MB went up to its box. The
		// process that left did not see it move, and cut it after five minutes.
		s.lab.closed(Trouble{To: "box", Slow: 120 * time.Millisecond}, 100*time.Hour) // comes before the line of thin
		mac, _ := s.thin()
		c := mac.chat("s1", opus)
		c.sees(longChat)
		time.AfterFunc(5*time.Second, mac.deploy)
		a := c.turn()
		s.say("the laptop is updated while the chat goes to its box, which takes more than five minutes. Its agent has the answer: %v", a.Code == 200 && a.Took > 5*time.Minute)
	}},
	{"a-plain-claude-code-and-one-on-the-pool", virtual, func(s *Stage) {
		// The same turns from a Claude Code on its own login, which asks Anthropic itself, and from one on the pool. That one was given a
		// token and no login, so it does not name the feature that goes with a login. The plain one's headers are those of 2.1.354.
		mac := s.lab.machine("mac")
		mac.up()
		pooled, own := liked("a1"), &Account{Name: "yours", Week: 10}
		mac.hold(pooled)
		s.mu.Lock()
		s.add(own)
		own.machine = mac.id
		s.mu.Unlock()
		lines := func(head string) (all []string) {
			for line := range strings.Lines(head) {
				line = strings.TrimSpace(line)
				if features, ok := strings.CutPrefix(line, "Anthropic-Beta: "); ok { // in no order
					for _, one := range strings.Split(features, ",") {
						all = append(all, "Anthropic-Beta: "+strings.TrimSpace(one))
					}
					continue
				}
				all = append(all, line)
			}
			slices.Sort(all)
			return all
		}
		var seen [2][]string
		for i, on := range []string{"plain", "pooled"} {
			c := mac.chat(on, opus, slices.Clone(claudeCode)...)
			if i == 0 {
				c.url, c.plain = "https://api.anthropic.com", true
				c.headers = append(c.headers, "Authorization", "Bearer "+own.access, "Anthropic-Beta", claudeCode[3]+",oauth-2025-04-20")
			}
			if a := c.turn(); a.Code != 200 {
				mac.stuck("%s: %s %v", on, a.said(), a.Err)
			}
			s.mu.Lock()
			seen[i] = lines(s.heads[len(s.heads)-1].home)
			s.mu.Unlock()
		}
		for i, only := range []string{"a plain one sends", "the pool sends"} {
			for _, line := range seen[i] {
				if !slices.Contains(seen[1-i], line) {
					s.say("only %s %q", only, line)
					s.judge.broke(pooledLikePlain, "only %s %q", only, line)
				}
			}
		}
		s.say("Anthropic sees %d lines of each, but for the token itself", len(seen[1]))
	}},
	{"what-a-provider-sees-behind-a-box", virtual, func(s *Stage) {
		// The same turns on a machine alone, on a laptop whose box serves them, and on a rented machine.
		plain := s.lab.machine("plain")
		plain.up()
		plain.hold(liked("p1"), &Account{Name: "px", Codex: true, Week: 30, WeekRolls: hours(20)})
		one, two := s.lab.boxes([]*Account{liked("b1"), {Name: "bx", Codex: true, Week: 30, WeekRolls: hours(20)}}, []*Account{disliked("c1")})
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(&Account{Name: "m1", Week: 100, WeekRolls: hours(90)}, &Account{Name: "mx", Codex: true, Week: 100, WeekRolls: hours(90)})
		mac.knows(one, two)
		codex := []string{"User-Agent", "codex_cli_rs/0.177.4 (Linux; x86_64) xterm", "Originator", "codex_cli_rs", "Openai-Beta", "responses=experimental", "Accept", "text/event-stream"}
		for _, m := range []*Machine{plain, mac, s.lab.rented("rented", one, two)} {
			s.quietly(func() {
				c, x, other := m.chat(m.name+"-1", opus, claudeCode...), m.chat(m.name+"-2", gpt, codex...), m.chat(m.name+"-3", opus)
				for _, long := range []int{0, 40 << 10, 1200 << 10, 10, 0} { // short, packed, asked for, only what is new, and short again
					if long > 0 {
						c.sees(long)
						other.sees(long)
					}
					for _, each := range []*Chat{c, x, other} {
						each.until(5*time.Second, 5)
					}
					c.small()
					time.Sleep(10 * time.Minute)
				}
				c.model = sonnet // so the laptop's own daemon passes its turns on
				c.until(5*time.Second, 5)
				time.Sleep(time.Minute)
				c.until(5*time.Second, 5)
			})
		}
		s.World.mu.Lock()
		defer s.World.mu.Unlock()
		for _, h := range s.heads {
			s.tape.line("of a turn that its agent sends as %s a provider sees\n    %s", h.kind, strings.ReplaceAll(h.home, "\n", "\n    "))
		}
		s.tape.line("%d turns came through a box, and to the provider as the same ones do without", s.held)
	}},
}
