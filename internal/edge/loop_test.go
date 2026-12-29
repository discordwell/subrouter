//go:build edge

package edge

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

func init() { scenarios = append(scenarios, loop...) }

// An answer of a provider in a table: to a turn of a chat that lives on the first of two accounts.
type said struct {
	words  string
	answer Answer
}

// comesOf is what comes of a turn that is answered like this, once or until the provider is well again two minutes later: what
// the agent gets, how often each account was asked, and where the next two turns go.
func (s *Stage) comesOf(n int, how string, codex, socket, anew bool, a said, times int) string {
	m := s.lab.machine(fmt.Sprintf("%s%d", how, n))
	m.up()
	first, second := liked(fmt.Sprintf("a-%s%d", how, n)), disliked(fmt.Sprintf("b-%s%d", how, n))
	first.Codex, second.Codex = codex, codex
	m.hold(first, second)
	c := m.chat(fmt.Sprintf("%s%d", how, n), map[bool]string{false: opus, true: gpt}[codex])
	turn := c.turn
	if socket {
		turn = c.SocketTurn
	}
	var out string
	s.quietly(func() {
		turn()
		time.Sleep(10 * time.Second)
		if anew {
			c.ends()
		}
		s.mu.Lock()
		from := len(s.calls)
		first.Next = slices.Repeat([]Answer{a.answer}, times)
		s.mu.Unlock()
		if times > 1 { // everybody who asks gets it
			s.set(second.Name, func(b *Account) { b.Next = slices.Repeat([]Answer{a.answer}, times) })
			time.AfterFunc(2*time.Minute, func() {
				s.set(first.Name, func(a *Account) { a.Next = nil })
				s.set(second.Name, func(b *Account) { b.Next = nil })
			})
		}
		got := turn()
		s.mu.Lock()
		asked := map[string]int{}
		for _, call := range s.calls[from:] {
			if call.Turn != "" {
				asked[call.Account[:1]]++
			}
		}
		first.Next, second.Next = nil, nil
		s.mu.Unlock()
		then := ""
		for range 2 {
			time.Sleep(3 * time.Minute)
			if by := turn().By; by != "" {
				then += " " + by[:1]
			} else {
				then += " -"
			}
		}
		took := "at once"
		for _, d := range []time.Duration{10 * time.Second, time.Minute, 3 * time.Minute, 8*time.Minute + 30*time.Second} {
			if got.Took > d {
				took = "after more than " + strings.TrimSuffix(d.String(), "0s")
			}
		}
		if times > 1 && got.By != "" && asked["a"] > 3 && asked["b"] > 3 { // both were asked until they were well again, and chance decides who was first
			if then == strings.Repeat(" "+got.By[:min(1, len(got.By))], 2) {
				then = " it stays there"
			}
			if got.By != "" {
				got.Body = strings.ReplaceAll(got.Body, got.By, "a or b")
			}
		}
		out = fmt.Sprintf("%s, %s. Asked: a %s, b %s. Then%s", strings.ReplaceAll(strings.ReplaceAll(got.said(), first.Name, "a"), second.Name, "b"), took, tries(asked["a"]), tries(asked["b"]), then)
	})
	m.leaves()
	return out
}

// tries is a number of tries, exact while it does not depend on how long somebody happened to wait between two of them.
func tries(n int) string {
	switch {
	case n > 100:
		return "over 100"
	case n > 3:
		return "over 3"
	}
	return fmt.Sprint(n)
}

// leaves is an agent that goes away at some moment of a turn.
type leaving struct {
	words string
	after time.Duration
	when  func(*Stage, *Machine, *Machine, *Chat) // what the turn meets
}

var loop = []Scenario{
	{"what-each-answer-does-to-a-claude-turn", virtual, func(s *Stage) {
		all := []said{
			{"400, it asked for something wrong", Answer{Status: 400, Type: "invalid_request_error", Blames: true}},
			{"404, there is no such model", Answer{Status: 404, Type: "not_found_error", Blames: true}},
			{"413, it sent too much", Answer{Status: 413, Type: "request_too_large", Blames: true}},
			{"401, though the login is good", Answer{Status: 401, Type: "authentication_error"}},
			{"402, billing", Answer{Status: 402, Type: "billing_error"}},
			{"403, a permission", Answer{Status: 403, Type: "permission_error"}},
			{"403, a web page", Answer{Status: 403, Page: true}},
			{"408", Answer{Status: 408, Type: "timeout_error"}},
			{"429 without a word of why", Answer{Shed: true}},
			{"429, wait for five seconds", Answer{Shed: true, Wait: 5 * time.Second}},
			{"429, wait for eight minutes", Answer{Shed: true, Wait: 8 * time.Minute}},
			{"429, its week is used up", Answer{Wall: "7d"}},
			{"429, its five hours are used up", Answer{Wall: "5h"}},
			{"500", Answer{Status: 500}},
			{"502, a web page", Answer{Status: 502, Page: true}},
			{"503", Answer{Status: 503, Type: "api_error"}},
			{"504", Answer{Status: 504, Type: "timeout_error"}},
			{"529", Answer{Status: 529}},
			{"529, wait for twenty seconds", Answer{Status: 529, Wait: 20 * time.Second}},
			{"the connection closes", Answer{Drop: true}},
			{"the first word comes after two minutes", Answer{Slow: 2 * time.Minute}},
			{"200, and then an overload before the first word", Answer{Inside: "overloaded_error"}},
			{"200, and then a failure before the first word", Answer{Inside: "api_error"}},
			{"200, and then a limit before the first word", Answer{Inside: "rate_limit_error"}},
			{"200, and then a permission is missing", Answer{Inside: "permission_error"}},
			{"200, and an overload after the first words", Answer{Inside: "overloaded_error", Late: true}},
			{"200, and a failure after the first words", Answer{Inside: "api_error", Late: true}},
			{"200, and the connection closes after the first words", Answer{Cut: true}},
		}
		s.table = true
		for n, a := range all {
			s.say("%s. Once: %s", a.words, s.comesOf(n, "one", false, false, false, a, 1))
			if a.answer.Slow == 0 {
				s.say("    From everybody for two minutes: %s", s.comesOf(n, "all", false, false, false, a, 60))
			}
		}
	}},
	{"what-each-answer-does-to-a-codex-turn", virtual, func(s *Stage) {
		all := []said{
			{"400, it asked for something wrong", Answer{Status: 400, Type: "invalid_request_error", Blames: true}},
			{"404, there is no such model", Answer{Status: 404, Type: "model_not_found", Blames: true}},
			{"413, it sent too much", Answer{Status: 413, Type: "context_length_exceeded", Blames: true}},
			{"401, though the login is good", Answer{Status: 401, Type: "token_expired"}},
			{"402, the workspace is closed", Answer{Status: 402, Type: "deactivated_workspace"}},
			{"403, a permission", Answer{Status: 403, Type: "permission_error"}},
			{"403, a web page", Answer{Status: 403, Page: true}},
			{"429, too many requests", Answer{Shed: true}},
			{"429, wait for thirty seconds", Answer{Shed: true, Wait: 30 * time.Second}},
			{"429, wait for eight minutes", Answer{Shed: true, Wait: 8 * time.Minute}},
			{"429, its week is used up", Answer{Wall: "7d"}},
			{"429, its plan has no Codex", Answer{Status: 429, Type: "usage_not_included"}},
			{"500", Answer{Status: 500}},
			{"502, a web page", Answer{Status: 502, Page: true}},
			{"503", Answer{Status: 503, Type: "server_is_overloaded"}},
			{"the connection closes", Answer{Drop: true}},
			{"the first word comes after two minutes", Answer{Slow: 2 * time.Minute}},
			{"the model has no room, before the first word", Answer{Inside: "server_is_overloaded"}},
			{"a limit, before the first word", Answer{Inside: "usage_limit_reached"}},
			{"too many requests, before the first word", Answer{Inside: "rate_limit_exceeded"}},
			{"a failure, before the first word", Answer{Inside: "server_error"}},
			{"the model has no room, after the first words", Answer{Inside: "server_is_overloaded", Late: true}},
			{"a limit, after the first words", Answer{Inside: "usage_limit_reached", Late: true}},
			{"a failure, after the first words", Answer{Inside: "server_error", Late: true}},
			{"the connection closes after the first words", Answer{Cut: true}},
		}
		s.table = true
		for n, a := range all {
			for _, way := range []string{"HTTP", "socket", "upgrade"} {
				if way == "upgrade" && (a.answer.Status == 0 || a.answer.Page) || way == "socket" && a.answer.Page {
					continue
				}
				a.answer.Blames = a.answer.Blames && way == "HTTP"
				s.say("%s, %s. Once: %s", way, a.words, s.comesOf(n, way+"-one", true, way != "HTTP", way == "upgrade", a, 1))
				if a.answer.Slow == 0 {
					s.say("    From everybody for two minutes: %s", s.comesOf(n, way+"-all", true, way != "HTTP", way == "upgrade", a, 60))
				}
			}
		}
	}},
	{"an-agent-leaves-in-the-middle", virtual, func(s *Stage) {
		// Nobody waits for the answer any more. The turn goes nowhere from then on, and the chat stays where it is.
		slow := func(d time.Duration) func(*Stage, *Machine, *Machine, *Chat) {
			return func(s *Stage, _, _ *Machine, c *Chat) {
				s.set(c.was, func(a *Account) { a.Next = []Answer{{Slow: d}} })
			}
		}
		for n, l := range []leaving{
			{"while its provider thinks", 5 * time.Second, slow(30 * time.Second)},
			{"in the middle of the answer", 5 * time.Second, func(s *Stage, _, _ *Machine, c *Chat) {
				s.set(c.was, func(a *Account) { a.Next = []Answer{{Drips: 4 * time.Second}} })
			}},
			{"while its login is renewed", 3 * time.Second, func(s *Stage, _, _ *Machine, c *Chat) {
				s.mu.Lock()
				ends := s.account(c.was).expires
				s.slowRenewal = 8 * time.Second
				s.mu.Unlock()
				time.Sleep(time.Until(ends.Add(-10 * time.Minute)))
				c.turn() // its cache is warm
				time.Sleep(time.Until(ends.Add(time.Second)))
			}},
			{"after its account has put the turn off", 3 * time.Second, func(s *Stage, _, _ *Machine, c *Chat) {
				s.set(c.was, func(a *Account) { a.Next = slices.Repeat([]Answer{{Shed: true, Wait: 5 * time.Second}}, 4) })
			}},
			{"after an overload", 2 * time.Second, func(s *Stage, _, _ *Machine, c *Chat) {
				s.set(c.was, func(a *Account) { a.Next = slices.Repeat([]Answer{{Status: 529}}, 8) })
			}},
			{"while no provider can be reached", 20 * time.Second, func(s *Stage, mac, box *Machine, c *Chat) {
				s.lab.lose(mac, "api.anthropic.com", false)
				s.lab.lose(box, "api.anthropic.com", false)
				s.outage(time.Minute)
			}},
			{"while the box cannot be reached", 20 * time.Second, func(s *Stage, mac, box *Machine, c *Chat) { s.lab.refuses(box, time.Minute) }},
			{"while its turn is still on its way, over a line that crawls", 40 * time.Second, func(s *Stage, mac, box *Machine, c *Chat) {
				s.lab.closed(Trouble{From: mac.id, To: box.name, Slow: 300 * time.Millisecond}, 3*time.Minute)
				c.long = 400 << 10
			}},
			{"while six other turns run on its account", 5 * time.Second, func(s *Stage, mac, _ *Machine, c *Chat) {
				was := c.was
				s.set(was, func(a *Account) { a.Next = slices.Repeat([]Answer{{Slow: 20 * time.Second}}, 6) })
				for i := range 6 {
					other := mac.chat(fmt.Sprintf("%s-%d", c.name, i), opus)
					other.pin = was
					go other.turn()
				}
				time.Sleep(time.Second)
			}},
		} {
			for _, boxed := range []bool{false, true} {
				if !boxed && (strings.Contains(l.words, "box") || strings.Contains(l.words, "crawls")) {
					continue
				}
				where := map[bool]string{false: "here", true: "box"}[boxed]
				name := func(a string) string { return fmt.Sprintf("%s-%s%d", a, where, n) }
				mac, box := s.lab.machine(name("mac")), s.lab.machine(name("m")).box()
				mac.up()
				box.up()
				home, other := liked(name("home")), disliked(name("other"))
				home.LoginFor = 65 * time.Minute
				if boxed {
					mac.hold(other)
					box.hold(home, disliked(name("third")))
				} else {
					mac.hold(home, other)
					box.hold(disliked(name("third")))
				}
				mac.knows(box)
				c := mac.chat(name("s"), opus)
				var stays Answered
				later, named := 0, []string{}
				s.quietly(func() {
					c.turn()
					time.Sleep(20 * time.Second)
					l.when(s, mac, box, c)
					ctx, leave := context.WithTimeout(context.Background(), l.after)
					c.Turn(ctx)
					leave()
					gone := time.Now()
					s.mu.Lock()
					id := fmt.Sprintf("turn-%s-%d", c.name, s.turns[c.name])
					s.slowRenewal = 0
					s.mu.Unlock()
					time.Sleep(4 * time.Minute)
					s.mu.Lock()
					for _, call := range s.calls {
						if call.Turn == id && call.At.After(gone.Add(2*time.Second)) {
							later++
						}
					}
					s.mu.Unlock()
					named = mac.namesAfter(gone, c.name, home.Name)
					s.set(home.Name, func(a *Account) { a.Next = nil })
					c.long = 0
					stays = c.until(10*time.Second, 5)
				})
				by := "nobody"
				if stays.By != "" {
					by, _, _ = strings.Cut(stays.By, "-")
				}
				s.say("its account is %s. The agent leaves %s: a provider is asked for the turn %d times after that. The daemon's log names %v beside its account. The next turn goes to %s", map[bool]string{false: "at home", true: "on the box"}[boxed], l.words, later, named, by)
				mac.leaves()
				box.leaves()
			}
		}
	}},
	{"codex-is-throttled-for-a-moment-on-its-socket", virtual, func(s *Stage) {
		// 429 route_rate_limit_exceeded, 31 times in 30 minutes on 2026-12-22, for 20 to 45 seconds. A turn on a socket waits
		// the pause out, and the chat stays with its cache.
		m := s.lab.machine("mac")
		m.up()
		m.hold(&Account{Name: "a", Codex: true, Week: 30, WeekRolls: hours(20)}, &Account{Name: "b", Codex: true, Week: 50, WeekRolls: hours(100)}, &Account{Name: "c", Codex: true, Week: 60, WeekRolls: hours(140)})
		c := m.chat("x1", gpt)
		c.SocketTurn()
		s.set("a", func(a *Account) { a.Next = []Answer{{Shed: true, Wait: 10 * time.Second}} })
		c.SocketTurn()
		time.Sleep(2 * time.Minute)
		s.set("a", func(a *Account) { a.Pauses = time.Now().Add(40 * time.Second) })
		c.SocketTurn()
		for range 2 {
			time.Sleep(2 * time.Minute)
			c.SocketTurn()
		}
		s.say("a pauses for forty seconds, and a new chat has no cache to wait for")
		s.set("a", func(a *Account) { a.Pauses = time.Now().Add(40 * time.Second) })
		m.chat("x2", gpt).SocketTurn()
		time.Sleep(2 * time.Minute)
		s.say("a and b take nothing for eight minutes, and c is free")
		for _, name := range []string{"a", "b"} {
			s.set(name, func(a *Account) { a.Pauses = time.Now().Add(8 * time.Minute) })
		}
		c.SocketTurn()
	}},
	{"a-codex-account-that-has-just-refused", virtual, func(s *Stage) {
		// The owner asked for it on 2026-09-28 (PATCHES §35): after a 429 the next pick does not land on the same account. This one
		// names no time, and a burst's refusals and successes come mixed, so half a minute counts and not a second.
		m := s.lab.machine("mac")
		m.up()
		m.hold(&Account{Name: "a", Codex: true, Week: 30, WeekRolls: hours(20)}, &Account{Name: "b", Codex: true, Week: 60, WeekRolls: hours(140)})
		c := m.chat("first", gpt)
		c.turn()
		s.set("a", func(a *Account) { a.Next = []Answer{{Shed: true}} })
		c.turn()
		time.Sleep(3 * time.Second)
		for i := range 6 {
			m.chat(fmt.Sprintf("new%d", i), gpt).turn()
			time.Sleep(2 * time.Second)
		}
		// Nobody who lives there leaves for it, even if the model had no room there a moment before.
		time.Sleep(10 * time.Minute)
		var live []*Chat
		for i := range 4 {
			live = append(live, m.chat(fmt.Sprintf("lives%d", i), gpt))
			live[i].turn()
		}
		s.set("a", func(a *Account) { a.Next = []Answer{{Inside: "server_is_overloaded"}, {Shed: true}} })
		for _, c := range live {
			c.turn()
			time.Sleep(2 * time.Second)
		}
	}},
	{"who-waits-for-a-pause-and-who-does-not", virtual, func(s *Stage) {
		pauses := func(name string, seconds int) {
			s.set(name, func(a *Account) { a.Pauses = time.Now().Add(time.Duration(seconds) * time.Second) })
		}
		took := func(what string, within int, does func()) {
			began := time.Now()
			does()
			s.say("%s. That took less than %d seconds: %v", what, within, time.Since(began) < time.Duration(within)*time.Second)
		}
		m := s.lab.machine("m")
		m.up()
		m.hold(&Account{Name: "a", Codex: true, Week: 30, WeekRolls: hours(60)}, &Account{Name: "spent", Codex: true, Week: 60, WeekRolls: hours(90)})
		c := m.chat("c", gpt)
		c.turn()
		pauses("a", 20)
		s.set("spent", func(a *Account) { a.Next = []Answer{{Wall: "7d", Slow: 24 * time.Second}} })
		took("the pause ends while a slow line still asks the spent account", 35, func() { c.turn() })
		time.Sleep(time.Minute)
		waits := func(c *Chat, paused ...string) (served func()) {
			for _, a := range paused {
				pauses(a, 55)
			}
			done := make(chan bool)
			go func() { c.persists(); close(done) }()
			time.Sleep(5 * time.Second)
			return func() { <-done }
		}
		served := waits(c, "a")
		m.lid(5 * time.Minute)
		took("a lid was closed for longer than the pause, and is open", 20, served)
		m.leaves()

		m = s.lab.machine("k", "SUBROUTER_PIN_ONLY_ACCOUNTS=kept")
		m.up()
		m.hold(&Account{Name: "kept", Week: 30, WeekRolls: hours(60), PinnedOnly: true}, &Account{Name: "b", Week: 30, WeekRolls: hours(90)})
		pinned, other := m.chat("pinned", opus), m.chat("other", opus)
		pinned.pin = "kept"
		pinned.turn()
		other.turn()
		served = waits(other, "b")
		took("a count of tokens is not held", 5, func() {
			code, _ := m.call("POST", "/v1/messages/count_tokens", map[string]any{"model": opus, "messages": []any{map[string]any{"role": "user", "content": "hello"}}})
			s.say("the count: %d", code)
		})
		served()
		served = waits(pinned, "kept")
		s.set("b", func(a *Account) { a.Week = 100 })
		took("nor is a chat while only an account pauses that it may not use", 5, func() { other.turn() })
		served()
		m.leaves()

		mac, _ := s.macAndBox([]*Account{{Name: "near", Week: 90, WeekRolls: hours(90)}}, []*Account{{Name: "far", Week: 10, WeekRolls: hours(60)}})
		c = mac.chat("lives-on-the-box", opus)
		c.turn()
		pauses("near", 55)
		pauses("far", 12)
		took("the box's account pauses for a shorter time than the laptop's", 25, func() { c.turn() })
		time.Sleep(2 * time.Minute)
		served = waits(c, "near", "far")
		took("the laptop's daemon stops and starts while the turn waits", 5, mac.restart)
		served()
		time.Sleep(2 * time.Minute)
		s.set("near", func(a *Account) { a.Week = 100 })
		pauses("far", 600)
		took("the laptop has nothing left, and the box's account pauses for ten minutes", 5, func() {
			first, second := 0, 0
			s.quietly(func() { first, second = c.turn().Code, c.turn().Code })
			s.say("two turns in a row are refused: %d and %d", first, second)
		})
	}},
	{"ten-long-chats-and-one-account-that-pauses", virtual, func(s *Stage) {
		// Seen live on 2026-12-22: OpenAI paused the one open account for 20 to 45 seconds again and again, each turn was refused after
		// its whole body had been read, and the agents came back at once: 1,069 of 1,703 requests in half an hour.
		for n, p := range []struct {
			words  string
			codex  bool
			pauses []int  // of each account, in seconds
			where  string // "spent": one account more, with nothing left. "tunnel": the agents come in at a box's public address. "box": the chats live on a box, and their own machine has nothing left. "room": a box has some, and the chats wait for their cache
			sends  int    // of the ten turns, at most
			within int    // seconds, to the last answer
		}{
			{"Claude, one account", false, []int{30}, "", 10, 65},
			{"Claude, two accounts", false, []int{55, 20}, "", 10, 50},
			{"Claude, and another account is spent for days", false, []int{40}, "spent", 10, 65},
			{"Claude, through a tunnel", false, []int{30}, "tunnel", 20, 65},
			{"Claude, on a box", false, []int{30}, "box", 10, 65},
			{"Claude, on a box whose other account is free", false, []int{45, 0}, "box", 10, 15},
			{"Claude, and a box has room", false, []int{30}, "room", 10, 65},
			{"Codex over HTTPS, one account", true, []int{45}, "", 10, 65},
			{"Codex over HTTPS, and another account is spent for days", true, []int{40}, "spent", 10, 65},
			{"Codex over HTTPS, on a box", true, []int{45}, "box", 10, 65},
			{"Codex over HTTPS, on a box whose other account is free", true, []int{45, 0}, "box", 10, 15},
			{"Codex over HTTPS, and a box has room", true, []int{45}, "room", 10, 65},
		} {
			m := s.lab.machine(fmt.Sprintf("m%d", n)).box()
			m.up()
			machines := []*Machine{m}
			var all []*Account
			for i := range p.pauses {
				all = append(all, &Account{Name: fmt.Sprintf("a%d-%d", n, i), Codex: p.codex, Week: 30, WeekRolls: hours(60)})
			}
			if p.where == "spent" {
				all = append(all, &Account{Name: fmt.Sprintf("a%d-spent", n), Codex: p.codex, Week: 30, WeekRolls: hours(90)})
			}
			m.hold(all...)
			from := m
			switch p.where {
			case "tunnel":
				from = s.lab.tunnelled(fmt.Sprintf("t%d", n), m)
				time.Sleep(time.Minute) // until the box knows its token
			case "room":
				box := s.lab.machine(fmt.Sprintf("b%d", n)).box()
				box.up()
				box.hold(&Account{Name: fmt.Sprintf("b%d-0", n), Codex: p.codex, Week: 80, WeekRolls: hours(160)})
				m.knows(box)
				machines = append(machines, box)
			case "box":
				from = s.lab.machine(fmt.Sprintf("l%d", n))
				from.up()
				from.hold(&Account{Name: fmt.Sprintf("l%d-spent", n), Codex: p.codex, Week: 100, WeekRolls: hours(90)})
				from.knows(m)
			}
			var slowest time.Duration
			sent, served, bodies := 0, 0, 0
			s.quietly(func() {
				var turns []func() Answered
				for i := range 10 {
					c := from.chat(fmt.Sprintf("m%d-s%d", n, i), map[bool]string{false: opus, true: gpt}[p.codex])
					c.turn()
					c.long = 1 << 20
					turns = append(turns, func() Answered {
						a, _ := c.persists()
						sent += s.turns[c.name] - 1
						return a
					})
				}
				for i, a := range all {
					s.set(a.Name, func(a *Account) {
						if i == len(p.pauses) {
							a.Week = 100
							return
						}
						a.Pauses = time.Now().Add(time.Duration(p.pauses[i]) * time.Second)
					})
				}
				heard, _ := os.ReadFile(m.log.Name())
				began := time.Now()
				var busy sync.WaitGroup
				for i, turn := range turns {
					busy.Go(func() {
						time.Sleep(time.Duration(i) * 50 * time.Millisecond)
						if turn().Code == 200 {
							served++
						}
						slowest = max(slowest, time.Since(began))
					})
				}
				busy.Wait()
				log, _ := os.ReadFile(m.log.Name())
				bodies = bytes.Count(log[len(heard):], []byte("msg=\"proxy request\""))
			})
			good := served == 10 && slowest < time.Duration(p.within)*time.Second && sent <= p.sends && (p.where != "box" || bodies <= 20)
			if !good {
				s.judge.broke(outageWaitedOut, "%s: %d of ten turns are served, the last after %v. The agents sent them %d times, and their account's machine got %d", p.words, served, slowest.Round(time.Second), sent, bodies)
			}
			s.say("%s. It pauses for %v seconds. Ten chats of a megabyte have one turn each. All are served within %d seconds and sent %d times at most: %v", p.words, p.pauses, p.within, p.sends, good)
			for _, m := range machines {
				m.leaves()
			}
		}
	}},
	{"a-hundred-chats-and-one-account", virtual, func(s *Stage) {
		// An account runs few turns side by side, or its provider refuses the rest. Whoever comes later waits, and is served.
		m := s.lab.machine("mac")
		m.up()
		a := &Account{Name: "a", Week: 30, WeekRolls: hours(60)}
		m.hold(a)
		s.mu.Lock()
		s.fault = func(string, int) Answer { return Answer{Slow: 4 * time.Second} }
		s.mu.Unlock()
		var slowest time.Duration
		var chats []*Chat
		gaveUp := 0
		s.quietly(func() {
			began := time.Now()
			var busy sync.WaitGroup
			for i := range 100 {
				c := m.chat(fmt.Sprintf("s%d", i), opus)
				chats = append(chats, c)
				busy.Go(func() {
					time.Sleep(time.Duration(i) * 5 * time.Millisecond)
					if _, gave := c.persists(); gave {
						gaveUp++
					}
					slowest = max(slowest, time.Since(began))
				})
			}
			busy.Wait()
		})
		answered, sent := 0, 0
		s.mu.Lock()
		for _, c := range chats {
			if sent += s.turns[c.name]; c.was != "" {
				answered++
			}
		}
		s.mu.Unlock()
		s.say("a hundred chats begin at once, and the only account needs four seconds for a turn. Never more than %d run at once. %d are answered, the last one within three minutes: %v. More than half of them had to send again: %v. Agents that give up: %d", a.most, answered, slowest < 3*time.Minute, sent > 150, gaveUp)
	}},
	{"a-new-chat-is-put-off", virtual, func(s *Stage) {
		// Its first turn is answered by another account, where its cache is from then on.
		m := s.lab.machine("mac")
		m.up()
		m.hold(&Account{Name: "a", Codex: true, Week: 30, WeekRolls: hours(20)}, &Account{Name: "b", Codex: true, Week: 60, WeekRolls: hours(140)}, liked("c"), disliked("d"))
		for _, name := range []string{"a", "c"} {
			s.set(name, func(a *Account) { a.Next = []Answer{{Shed: true, Wait: 4 * time.Minute}} })
		}
		for _, model := range []string{gpt, opus} {
			c := m.chat("new-"+model[:3], model)
			for range 4 {
				c.turn()
				time.Sleep(3 * time.Minute)
			}
		}
	}},
	{"an-account-puts-a-chat-off-without-a-word-of-when", virtual, func(s *Stage) {
		// The chat waits for its account, and goes where there is room once that has lasted for a minute.
		for n, p := range []struct {
			lives string // where the chat does. "nowhere": it begins then
			lasts time.Duration
			room  bool // on the other machine
		}{{"on the laptop", 20 * time.Second, true}, {"on the laptop", 10 * time.Minute, true}, {"on the box", 20 * time.Second, true}, {"on the box", 10 * time.Minute, true}, {"on the laptop", 20 * time.Second, false}, {"nowhere", 20 * time.Second, true}} {
			own, other := liked(fmt.Sprintf("own%d", n)), disliked(fmt.Sprintf("other%d", n))
			mac, box := s.lab.machine(fmt.Sprintf("mac%d", n)), s.lab.machine(fmt.Sprintf("box%d", n)).box()
			mac.up()
			box.up()
			if p.lives == "on the box" {
				mac, box = box, mac // for a moment
			}
			mac.hold(own)
			if p.room {
				box.hold(other)
			}
			if p.lives == "on the box" {
				mac, box = box, mac
			}
			mac.knows(box)
			var a, then Answered
			s.quietly(func() {
				c := mac.chat(fmt.Sprintf("s%d", n), opus)
				if p.lives != "nowhere" {
					c.turn()
				}
				time.Sleep(time.Minute)
				s.set(own.Name, func(a *Account) { a.Next = slices.Repeat([]Answer{{Shed: true}}, 1000) })
				time.AfterFunc(p.lasts, func() { s.set(own.Name, func(a *Account) { a.Next = nil }) })
				a = c.turn()
				time.Sleep(15 * time.Minute)
				then = c.turn()
			})
			s.say("it lives %s, that lasts for %v, and there is room elsewhere, %v: %d from %s, within ten seconds: %v, a minute: %v, two: %v. The next turn is served by %s", p.lives, p.lasts, p.room, a.Code, a.By, a.Took < 10*time.Second, a.Took < time.Minute, a.Took < 2*time.Minute, then.By)
		}
	}},
	{"a-codex-agent-leaves-in-the-middle", virtual, func(s *Stage) {
		// Somebody closes Codex while its socket has a turn. The socket closes, and nothing goes on for him.
		m := s.lab.machine("mac")
		m.up()
		m.hold(&Account{Name: "a", Codex: true, Week: 30, WeekRolls: hours(20)}, &Account{Name: "b", Codex: true, Week: 60, WeekRolls: hours(140)})
		for n, a := range []said{{"while the provider thinks", Answer{Slow: 30 * time.Second}}, {"after the turn was put off", Answer{Shed: true, Wait: 20 * time.Second}}, {"after the model had no room", Answer{Inside: "server_is_overloaded"}}} {
			c := m.chat(fmt.Sprintf("x%d", n), gpt)
			later := 0
			s.quietly(func() {
				c.SocketTurn()
				s.set("a", func(b *Account) { b.Next = slices.Repeat([]Answer{a.answer}, 5) })
				var done sync.WaitGroup
				done.Go(func() { c.socketTry(c.w.nextTurn(c.name)) })
				time.Sleep(3 * time.Second)
				if c.gone = true; c.socket != nil {
					c.socket.Close()
				}
				done.Wait()
				c.gone = false
				gone := time.Now()
				time.Sleep(3 * time.Minute)
				s.mu.Lock()
				for _, call := range s.calls {
					if strings.HasPrefix(call.Turn, fmt.Sprintf("turn-x%d-", n)) && call.At.After(gone.Add(2*time.Second)) {
						later++
					}
				}
				s.mu.Unlock()
				s.set("a", func(b *Account) { b.Next = nil })
			})
			s.say("the agent leaves %s: a provider is asked %d times after that. Its next turn goes to %s", a.words, later, c.SocketTurn().By)
		}
	}},
}

var logged = regexp.MustCompile(`(?:account|from_account|to_account|target_account)=([^ ]+)`)

// namesAfter is which accounts but its own the daemon's log names for a chat after some moment, at INFO or louder. Such a line
// had another agent take a healthy account for a broken one (2026-12-23).
func (m *Machine) namesAfter(gone time.Time, chat, own string) []string {
	text, _ := os.ReadFile(m.log.Name())
	names := []string{}
	for line := range strings.Lines(string(text)) {
		stamp, _, _ := strings.Cut(strings.TrimPrefix(line, "time="), " ")
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || at.Before(gone) || strings.Contains(line, "level=DEBUG") || !strings.Contains(line, "session="+chat+" ") {
			continue
		}
		for _, name := range logged.FindAllStringSubmatch(line, -1) {
			short, _, _ := strings.Cut(name[1], "-")
			if name[1] != own && name[1] != `""` && !slices.Contains(names, short) {
				names = append(names, short)
			}
		}
	}
	slices.Sort(names)
	return names
}
