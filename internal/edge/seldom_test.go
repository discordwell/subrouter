//go:build edge

package edge

import (
	"cmp"
	"embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

func init() { scenarios = append(scenarios, seldom...) }

// goOn has these chats try until each has an answer, all at the same time, and says who gave it.
func (s *Stage) goOn(chats []*Chat, pause time.Duration, tries int) (went map[string]int) {
	went = map[string]int{}
	s.quietly(func() {
		var all sync.WaitGroup
		for i, c := range chats {
			all.Go(func() {
				time.Sleep(time.Duration(i) * 20 * time.Millisecond)
				if a := c.until(pause, tries); a.Code != 200 {
					c.was = "nobody"
				}
			})
		}
		all.Wait()
	})
	for _, c := range chats {
		went[c.was]++
	}
	return went
}

// works has somebody work on an account of this machine every minute, which shows the daemon that its own network is there.
func (m *Machine) works(account string) {
	c := m.chat(background+account, opus)
	c.pin, c.model = account, haiku // for which a week that is used up is no limit
	go func() {
		for m.gone.IsZero() {
			c.turn()
			time.Sleep(time.Minute)
		}
	}()
}

// Situations that come up once in weeks. What the program does in them ran next to never on the live machines (step 6 of the
// rebuild), and somebody who meets one has nothing else.
var seldom = []Scenario{
	{"forty-chats-begin-while-only-the-box-has-a-way-out", virtual, func(s *Stage) {
		mac, _ := s.macAndBox([]*Account{liked("m1")}, []*Account{disliked("b1"), disliked("b2"), disliked("b3")})
		mac.chat("s0", opus).turn()
		s.lab.lose(mac, "api.anthropic.com", false)
		s.lab.closed(Trouble{From: mac.id, To: "provider", Err: noName}, 3*time.Minute)
		var all []*Chat
		for i := range 40 {
			all = append(all, mac.chat(fmt.Sprintf("n%d", i), opus))
		}
		began := time.Now()
		went := s.goOn(all, 5*time.Second, 5)
		s.say("the laptop reaches its box and no provider for three minutes. Forty chats begin within a second, and all have an answer within a minute: %v. Nobody serves %d of them", time.Since(began) < time.Minute, went["nobody"])
	}},
	{"a-chat-gives-up-on-its-box-and-comes-back", virtual, func(s *Stage) {
		for n, then := range []string{"nothing has changed", "the box is back", "the laptop's own account has its week back", "an account on the other box has them back"} {
			name := func(a string) string { return fmt.Sprintf("%s-%d", a, n) }
			mac, one, two := s.lab.machine(name("mac")), s.lab.machine(name("one")).box(), s.lab.machine(name("two")).box()
			own, there := &Account{Name: name("m1"), Week: 100, WeekRolls: hours(9)}, &Account{Name: name("c1"), Week: 40, Five: 100, FiveRolls: hours(9)}
			if n == 2 {
				own.WeekRolls = time.Now().Add(100 * time.Minute)
			}
			if n == 3 {
				there.FiveRolls = time.Now().Add(100 * time.Minute)
			}
			for i, m := range []*Machine{mac, one, two} {
				m.up()
				m.hold([]*Account{own, liked(name("b1")), there}[i])
			}
			mac.knows(one, two)
			mac.works(own.Name)
			c := mac.chat(name("s"), opus)
			c.turn()
			s.lab.off(one, 10*time.Hour)
			s.say("the chat's box is gone, and nobody else has room")
			var a Answered
			s.quietly(func() {
				for began := time.Now(); time.Since(began) < 80*time.Minute; time.Sleep(20 * time.Second) {
					a = c.turn()
				}
			})
			s.say("after 80 minutes its agent is told: %s%s", a.said(), joined(a.notes()))
			if n == 1 {
				s.lab.over(one)
				s.mu.Lock()
				for i := range s.lab.troubles {
					if t := &s.lab.troubles[i]; t.To == one.name {
						t.Ends = time.Now()
					}
				}
				s.mu.Unlock()
			}
			if n == 2 { // the laptop sleeps, so its daemon has to find out anew that the box is gone, for a quarter of an hour. Awake, it depends on seconds whether it still knows
				mac.lid(30 * time.Minute)
			} else {
				time.Sleep(30 * time.Minute)
			}
			s.say("half an hour later somebody comes back to it, and %s", then)
			for range 3 {
				a := c.turn()
				s.say("it takes less than a minute: %v", a.Took < time.Minute)
				time.Sleep(20 * time.Second)
			}
			if n == 2 {
				s.quietly(func() {
					for began := time.Now(); a.Code != 200 && time.Since(began) < 30*time.Minute; time.Sleep(20 * time.Second) {
						a = c.turn()
					}
				})
				s.say("within half an hour it goes on on %s", a.By)
			}
			for _, m := range []*Machine{mac, one, two} {
				m.leaves()
			}
		}
	}},
	{"two-turns-of-a-chat-while-it-gets-a-new-place", virtual, func(s *Stage) {
		mac, one, two := s.macAndTwo(disliked("m1"), liked("b1"), disliked("c1"))
		two.hold(disliked("c2")) // as good as c1
		mac.works("m1")
		c := mac.chat("s1", opus)
		c.turn()
		s.lab.off(one, 10*time.Hour)
		s.say("the chat's box is gone. Each time its agent asks for a title too, half a second after the turn")
		s.mu.Lock()
		s.fault = func(string, int) Answer { return Answer{Slow: 6 * time.Second} }
		s.mu.Unlock()
		title, by := mac.chat("s1", haiku), ""
		title.aside = true
		s.quietly(func() {
			for began := time.Now(); time.Since(began) < 80*time.Minute && c.was == "b1"; time.Sleep(10 * time.Second) {
				done := make(chan Answered)
				go func() { time.Sleep(500 * time.Millisecond); done <- title.turn() }()
				c.turn()
				by = (<-done).By
			}
		})
		if by == "" { // its eight minutes were over at that very moment, and an agent asks for a title again
			s.quietly(func() { by = title.turn().By })
		}
		s.say("it goes on on %s, and so does the title: %v", c.was, by == c.was)
		s.quietly(func() {
			for range 5 {
				c.turn()
			}
		})
		s.say("and it stays on %s", c.was)
	}},
	{"thirty-chats-of-a-box-that-is-gone", virtual, func(s *Stage) {
		// The owner, 2026-11-19: other boxes first, the laptop last. And on 2026-12-25 for a chat that has waited for an hour: it is
		// placed as a new one is. No account gets more than it takes while another one has room, and no chat is left waiting.
		for n, room := range []string{"the other box has two accounts with much room", "the other box has one account that is nearly used up"} {
			name := func(a string) string { return fmt.Sprintf("%s-%d", a, n) }
			mac, one, two := s.lab.machine(name("mac")), s.lab.machine(name("one")).box(), s.lab.machine(name("two")).box()
			theirs := []*Account{disliked(name("c1")), disliked(name("c2"))}
			if n == 1 {
				theirs = []*Account{{Name: name("c1"), Week: 97, WeekRolls: hours(140)}}
			}
			for i, m := range []*Machine{mac, one, two} {
				m.up()
				m.hold([][]*Account{{disliked(name("m1"))}, {liked(name("b1")), liked(name("b2"))}, theirs}[i]...)
			}
			mac.knows(one, two)
			mac.works(name("m1"))
			s.lab.burn = 0.01
			var all []*Chat
			s.quietly(func() {
				for i := range 30 {
					c := mac.chat(fmt.Sprintf("m%d-s%d", n, i), opus)
					c.turn()
					all = append(all, c)
				}
			})
			s.lab.off(one, 10*time.Hour)
			for _, a := range append(theirs, &Account{Name: name("m1")}) {
				s.set(a.Name, func(a *Account) { a.Next = slices.Repeat([]Answer{{Slow: time.Minute}}, len(all)) }) // a chat counts while it has a turn
			}
			went := s.goOn(all, 20*time.Second, 12) // each try takes eight minutes, and they wait for an hour
			s.say("thirty chats live on a box, and it is gone. %s: %d go to its accounts, %d to the laptop's own, %d to nobody", room, went[name("c1")]+went[name("c2")], went[name("m1")], went["nobody"])
			if went["nobody"] > 0 {
				s.judge.broke(silentBox, "%d of thirty chats of a box that is gone were left waiting: %v", went["nobody"], went)
			}
			for _, a := range []string{"c1", "c2", "m1"} {
				if went[name(a)] > takes+2 && (n == 0 || a != "m1") { // who is last gets the rest
					s.judge.broke(burstFits, "%s got %d of the thirty chats of a box that is gone: %v", name(a), went[name(a)], went)
				}
			}
			for _, m := range []*Machine{mac, one, two} {
				m.leaves()
			}
		}
	}},
	{"a-pin-follows-its-account", virtual, func(s *Stage) {
		// The small tests leave it to this story what a pin is told that no machine has.
		mac := s.lab.machine("mac")
		one, two := s.lab.machine("one", "SUBROUTER_PUBLIC_ADMIN=1").box().joins(), s.lab.machine("two", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()
		b1 := liked("b1")
		for i, m := range []*Machine{mac, one, two} {
			m.up()
			m.hold([]*Account{b1, disliked("b2"), disliked("c1")}[i])
		}
		mac.servedBy(true, false, one, two)
		mac.knows(one, two)
		c := mac.chat("p1", opus)
		c.pin = "b1"
		c.turn()
		moved := strings.Split(mac.says("claude", "move", "b1", "two"), "\n")
		s.say("$ sr claude move b1 two\n    %s", moved[len(moved)-1])
		b1.machine = two.id
		time.Sleep(time.Minute)
		c.turn()
		for _, name := range []string{"nobody", "b1"} {
			if name == "b1" {
				s.lab.refuses(two, 40*time.Second)
				s.say("the box with b1 restarts, and is back in 40 seconds")
			}
			c := mac.chat("p-"+name, opus)
			c.pin = name
			a := c.turn()
			s.say("it takes less than two minutes: %v", a.Took < 2*time.Minute)
		}
	}},
	{"where-a-bare-claude-starts", virtual, func(s *Stage) {
		// The daemon puts one of its accounts where Claude Code finds it when somebody starts it without Subrouter. He notices when
		// that one can serve nobody.
		for n, c := range []struct {
			words string
			hits  func(*Account) // what happens to the account that it stands on
			env   string
		}{
			{"nothing happens", func(*Account) {}, ""},
			{"its week is used up", func(a *Account) { a.Week = 100 }, ""},
			{"its five hours are used up", func(a *Account) { a.Five, a.FiveRolls = 100, time.Now().Add(4*time.Hour) }, ""},
			{"its login has ended", func(a *Account) { a.Dead = true }, ""},
			{"its owner keeps a fifth of its week", func(a *Account) { a.Week, a.Keeps = 85, 20 }, "SUBROUTER_RESERVED_ACCOUNTS=a1-%[1]d=0.2,a2-%[1]d=0.2,a3-%[1]d=0.2"},
			{"it refuses turns for its week, though its usage page reads well", func(a *Account) { a.Next = []Answer{{Wall: "7d"}, {Wall: "7d"}} }, ""},
		} {
			if c.env != "" {
				c.env = fmt.Sprintf(c.env, n)
			}
			m := s.lab.machine(fmt.Sprintf("m%d", n), c.env)
			m.up()
			for i, a := range []*Account{{Week: 40, WeekRolls: hours(18)}, {Week: 30, WeekRolls: hours(60)}, {Week: 50, WeekRolls: hours(130)}} {
				a.Name = fmt.Sprintf("a%d-%d", i+1, n)
				m.hold(a)
			}
			time.Sleep(25 * time.Minute)
			first := m.active()
			s.set(first, c.hits)
			m.chat(fmt.Sprintf("m%d-c", n), opus).turn()
			seen := []string{}
			for range 6 {
				time.Sleep(12 * time.Minute)
				now := m.active()
				if len(seen) == 0 || seen[len(seen)-1] != now {
					seen = append(seen, now)
				}
				s.mu.Lock()
				a := s.account(now)
				if ok := a.can(opus, time.Now()); !ok {
					s.judge.broke(servedWhileAnyoneCan, "%s: a bare claude starts on %s, which can serve nobody, though others can", c.words, now)
				}
				s.mu.Unlock()
			}
			s.say("a bare claude starts on %s, and %s. Within 72 minutes: %s", first, c.words, strings.Join(seen, ", then "))
			m.leaves()
		}
	}},
	{"a-pin-on-an-account-that-cannot-serve", virtual, func(s *Stage) {
		// Whoever named an account is told what is wrong with it, and whether to try again.
		accounts := func(where string) []*Account {
			return []*Account{{Name: "kept-" + where, Week: 85, Keeps: 20, WeekRolls: hours(60)}, {Name: "ended-" + where, Week: 40}, {Name: "held-" + where, Week: 40, LoginFor: 65 * time.Minute},
				{Name: "week-" + where, Week: 40, WeekRolls: hours(50)}, {Name: "hours-" + where, Week: 40, FiveRolls: hours(2)},
				{Name: "ckept-" + where, Codex: true, Week: 85, Keeps: 20, WeekRolls: hours(60)}, {Name: "cended-" + where, Codex: true, Week: 40}, {Name: "cweek-" + where, Codex: true, Week: 40, WeekRolls: hours(50)}}
		}
		keeps := "SUBROUTER_RESERVED_ACCOUNTS=kept-here=0.2,kept-there=0.2,ckept-here@example.com=0.2,ckept-there@example.com=0.2"
		mac, box := s.lab.machine("mac", keeps), s.lab.machine("box", keeps).box()
		mac.up()
		box.up()
		here, there := accounts("here"), accounts("there")
		mac.hold(append(here, liked("m1"))...)
		box.hold(append(there, liked("b1"))...)
		mac.knows(box)
		time.Sleep(66 * time.Minute)
		for _, a := range append(here, there...) {
			s.set(a.Name, func(a *Account) {
				switch what, _, _ := strings.Cut(strings.TrimPrefix(a.Name, "c"), "-"); what {
				case "ended":
					a.Dead = true
				case "held":
					a.OnHold = true
				case "week":
					a.Week = 100
				case "hours":
					a.Five, a.FiveRolls = 100, time.Now().Add(2*time.Hour)
				}
			})
		}
		for _, a := range append(here, there...) {
			if a.Codex && a.machine != mac.id {
				continue // the name of a box's Codex account is of no use to a laptop
			}
			c := mac.chat("p-"+a.Name, map[bool]string{false: opus, true: gpt}[a.Codex])
			if c.pin = a.Name; a.Codex {
				if row := mac.row(mac.page(), a); row != nil {
					c.pin = row.ID
				}
			}
			answer := c.turn()
			s.say("%s: told within a minute: %v. Its agent tries again by itself: %v", a.Name, answer.Took < time.Minute, answer.Header.Get("X-Should-Retry") != "false" && slices.Contains(triedAgain, answer.Code))
		}
	}},
	{"more-chats-wait-than-a-daemon-keeps", virtual, func(s *Stage) {
		d := s.daemon("mac")
		d.hold(liked("a1"), disliked("a2"))
		var all []*Chat
		s.quietly(func() {
			for i := range 262 {
				all = append(all, d.chat(fmt.Sprintf("s%d", i), opus))
				all[i].turn()
			}
		})
		s.lab.lose(d.(*Machine), "api.anthropic.com", false)
		s.outage(4 * time.Minute)
		began, waited, told := time.Now(), 0, 0
		s.quietly(func() {
			var busy sync.WaitGroup
			for _, c := range all {
				busy.Go(func() {
					for first := true; ; first = false {
						a := c.turn()
						if first && a.Took > time.Minute {
							waited++
						} else if first && a.Code != 200 {
							told++
						}
						if a.Code == 200 {
							return
						}
						time.Sleep(20 * time.Second)
					}
				})
			}
			busy.Wait()
		})
		s.say("no provider for four minutes, and the daemon keeps 256 turns. Of 262 chats %d wait in it, and %d are told so at once and try again. All have an answer within five minutes: %v", waited, told, time.Since(began) < 5*time.Minute)
	}},
	{"a-codex-socket-lasts-an-hour", virtual, func(s *Stage) {
		m := s.lab.machine("mac")
		m.up()
		m.hold(&Account{Name: "c1", Codex: true, Week: 30, WeekRolls: hours(20)}, &Account{Name: "c2", Codex: true, Week: 60, WeekRolls: hours(100)})
		s.watch(m)
		c := m.chat("x1", gpt)
		for range 5 {
			c.SocketTurn()
			time.Sleep(15*time.Minute + 5*time.Second)
		}
		s.say("nobody types for seventy minutes")
		time.Sleep(70 * time.Minute)
		c.SocketTurn()
	}},
	{"what-other-programs-read", virtual, func(s *Stage) {
		// A status line, claude-route and the scripts of a deploy read these. A field that is gone leaves them blind.
		mac, box := s.macAndBox([]*Account{liked("m1"), {Name: "x1", Codex: true, Week: 40}}, []*Account{disliked("b1")})
		mac.chat("s1", opus).turn()
		pinned := mac.chat("s2", opus)
		pinned.pin = "b1"
		pinned.turn()
		pinned.pin = ""
		mac.chat("s3", gpt).turn()
		mac.settle()
		for _, m := range []*Machine{mac, box} {
			for _, path := range []string{"health", "ready", "usage-status", "peers/usage-status", "sessions", "accounts", "drain-status", "budget.json", "burn.json", "token-usage", "errors", "pool.json", "stream-stats", "traffic", "peers/account-names"} {
				code, body := m.call("GET", "/_subrouter/"+path, nil)
				s.say("%s: GET %s -> %d %s", m.name, path, code, fields(body))
			}
		}
	}},
	{"what-upstreams-programs-read", virtual, func(s *Stage) {
		// The owner, 2026-12-29: "if enroll-isolated and proxy-scope came with sr then I'm fine keeping them. other people have different
		// setups". So a script or an sr of upstream's finds here what it found there. testdata/upstream has what its last commit that is
		// merged here, ec86e8cb, answered on that day. What it says and we do not is named in docs/upgrades.md.
		mac := s.lab.machine("mac")
		mac.up()
		mac.key(vendor{name: "claude"}, "anthropic-key")
		mac.hold(liked("m1"), &Account{Name: "x1", Codex: true, Week: 40})
		mac.chat("s1", opus).turn()
		mac.chat("s2", gpt).turn()
		for _, name := range []string{"health", "usage-status", "traffic", "device-usage", "claude-key-credit", "account-state", "codex-capacity"} {
			_, body := mac.call("GET", "/_subrouter/"+name, nil)
			s.lacks(name, body)
		}
		_, metrics := mac.call("GET", "/_subrouter/metrics", nil)
		names := strings.Fields(string(must1(upstreams.ReadFile("testdata/upstream/metrics.txt"))))
		s.say("metrics lacks %s", strings.Join(slices.DeleteFunc(names, func(name string) bool { return strings.Contains(string(metrics), "# TYPE "+name+" ") }), " "))
		for line := range strings.Lines(string(metrics)) {
			if strings.HasPrefix(line, "subrouter_routed_requests_total") {
				s.say("  %s", strings.TrimSpace(line))
			}
		}
		// Upstream's said: anthropic-key  $200.00 of $200.00 left, expires 2027-01-28 16:59Z, burn $0.00/h, on schedule (defaulted; set with sr key-credit set)
		s.say("sr key-credit: %s", mac.says("key-credit"))
	}},
	{"what-the-daemon-says-of-its-chats", virtual, func(s *Stage) {
		// The owner's status line shows for each chat the account and the machine that it runs on.
		m1, m2 := liked("m1"), disliked("m2")
		m1.Five, m1.FiveRolls, m2.Five, m2.FiveRolls = 100, time.Now().Add(5*time.Minute), 100, time.Now().Add(5*time.Minute)
		mac, box := s.macAndBox([]*Account{m1, m2}, []*Account{{Name: "b1", Week: 5, WeekRolls: hours(165)}})
		here, there := mac.chat("s1", opus), mac.chat("s2", opus)
		there.turn()
		time.Sleep(10 * time.Minute)
		where := func(when string) {
			for _, c := range []*Chat{here, there} {
				c.turn()
			}
			time.Sleep(10 * time.Second)
			for _, m := range []*Machine{mac, box} {
				var list []lives
				_, body := m.call("GET", "/_subrouter/sessions", nil)
				must(json.Unmarshal(body, &list))
				said := []string{}
				for _, l := range list {
					if l.By == "remote" {
						l.Account = l.Remote + " at " + l.Peer
					}
					said = append(said, l.Session+" on "+l.Account)
				}
				slices.Sort(said)
				s.say("%s, %s: %s", when, m.name, strings.Join(said, ", "))
			}
		}
		where("in the beginning")
		mac.restart()
		where("the laptop's daemon is restarted")
		s.set("m1", func(a *Account) { a.Week = 100 })
		where("the week of m1 is used up")
		s.set("m2", func(a *Account) { a.Week = 100 })
		where("so is that of m2")
		box.deploy()
		s.set("b1", func(a *Account) { a.Next = slices.Repeat([]Answer{{Shed: true}}, 6) }) // each is tried three times
		where("the box is updated, and b1 puts two turns off")
		time.Sleep(50 * time.Minute)
		where("fifty minutes later")
	}},
	{"what-each-account-has-used", virtual, func(s *Stage) {
		// The owner, 2026-11-29: "I want to track the tokenomics by account".
		mac, box := s.macAndBox([]*Account{liked("m1"), {Name: "x1", Codex: true, Week: 40}}, []*Account{disliked("b1")})
		c, other, x := mac.chat("s1", opus), mac.chat("s2", fable), mac.chat("s3", gpt)
		s.set("b1", func(a *Account) { a.Lacks = "" })
		other.pin = "b1"
		for i := range 4 {
			c.turn()
			if i < 2 {
				other.turn()
			}
			if x.turn(); i == 1 {
				x.SocketTurn()
				mac.restart()
				box.deploy()
			}
			time.Sleep(20 * time.Minute)
		}
		type used struct {
			ID, Label  string
			Tokenomics map[string]struct {
				Requests int
				Tokens   map[string]int
				USD      map[string]float64 `json:"api_usd"`
				By       []struct {
					Model    string
					Requests int
				} `json:"by_model"`
			}
		}
		say := func(of string, rows []used) {
			for _, r := range rows {
				for _, w := range []string{"24h", "7d"} {
					u, list := r.Tokenomics[w], []string{}
					for _, m := range u.By {
						list = append(list, fmt.Sprintf("%s %d", m.Model, m.Requests))
					}
					slices.Sort(list)
					s.say("%s says of %s in %s: %d requests (%s), %v tokens, $%.4f", of, strings.Split(r.Label, "@")[0], w, u.Requests, strings.Join(list, ", "), u.Tokens, u.USD["total"])
				}
			}
		}
		for _, m := range []*Machine{mac, box} {
			var rows []used
			m.call("GET", "/_subrouter/usage-status?detail=1", nil)
			time.Sleep(2 * time.Minute)
			_, body := m.call("GET", "/_subrouter/usage-status?detail=1", nil)
			must(json.Unmarshal(body, &rows))
			say(m.name, rows)
		}
		s.say("$ sr status b1\n    %s", strings.ReplaceAll(must2(mac.tries("status", "b1")), "\n", "\n    "))
	}},
}

func must2(said string, err error) string {
	if err != nil {
		return said + "\n" + err.Error()
	}
	return said
}

//go:embed testdata/upstream
var upstreams embed.FS

// lacks says which fields of upstream's answer ours does not have.
func (s *Stage) lacks(name string, ours []byte) {
	has, gone := strings.Fields(fields(ours)), []string{}
	for _, field := range strings.Fields(fields(must1(upstreams.ReadFile("testdata/upstream/" + name + ".json")))) {
		if !slices.Contains(has, field) {
			gone = append(gone, field)
		}
	}
	s.say("%s lacks %s", name, cmp.Or(strings.Join(gone, " "), "nothing"))
}

// fields is the names of all that a JSON answer carries, without what depends on the hour.
func fields(body []byte) string {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return fmt.Sprintf("%.60q", body)
	}
	names := map[string]bool{}
	var walk func(at string, v any)
	walk = func(at string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, inner := range v {
				walk(at+"."+k, inner)
			}
		case []any:
			for _, inner := range v {
				walk(at+"[]", inner)
			}
		default:
			names[strings.TrimPrefix(at, ".")] = true
		}
	}
	walk("", v)
	list := []string{}
	for name := range names {
		list = append(list, name)
	}
	slices.Sort(list)
	return strings.Join(list, " ")
}
