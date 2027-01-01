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

func init() { scenarios = append(scenarios, places...) }

// Where a chat goes, in situations that nobody had thought of before sixteen faults were planted (2026-12-23): five of them went
// unseen by the net.
var places = []Scenario{
	{"a-share-is-kept-and-fable-runs-low", virtual, func(s *Stage) {
		// The share that the owner keeps back is one of the week. How much of its Fable is left says nothing of that.
		mac := s.lab.machine("mac", "SUBROUTER_RESERVED_ACCOUNTS=a1=0.2")
		mac.up()
		mac.hold(&Account{Name: "a1", Week: 30, WeekRolls: hours(40), Fable: 60, Keeps: 20}, &Account{Name: "a2", Week: 50, WeekRolls: hours(100), Fable: 40})
		s.watch(mac)
		c := mac.chat("s1", fable)
		c.turn()
		for _, used := range []float64{75, 85, 95} {
			s.set("a1", func(a *Account) { a.Fable = used })
			time.Sleep(5 * time.Minute)
			s.say("%.0f%% of the Fable of a1 are used, and 30%% of its week", used)
			c.turn()
			mac.chat(fmt.Sprintf("new%.0f", used), fable).turn()
		}
	}},
	{"a-box-takes-turns-and-shows-no-page", virtual, func(s *Stage) {
		// Somebody writes the box's list of tokens anew and gives the laptop the right of a rented machine: its turns pass, and the page
		// with the box's accounts is refused. The laptop knew them once.
		// The laptop's own account has a little left, and as many chats at work as that pays for.
		mac, box := s.macAndBox([]*Account{{Name: "m1", Week: 90, WeekRolls: hours(140)}}, []*Account{liked("b1"), disliked("b2")})
		c := mac.chat("s1", opus)
		c.turn()
		list := filepath.Join(box.home, ".subrouter/access-tokens.json")
		text := string(must1(os.ReadFile(list)))
		s.set("m1", func(a *Account) {
			for range 12 {
				a.Next = append(a.Next, Answer{Slow: 2 * time.Minute})
			}
		})
		s.say("%d right of a peer in the list of tokens", strings.Count(text, `"peer"`))
		must(os.WriteFile(list, []byte(strings.ReplaceAll(text, `"peer"`, `"membership"`)), 0o600))
		for _, minutes := range []int{5, 20, 40} {
			answered := 0
			s.quietly(func() {
				for range minutes / 5 {
					time.Sleep(5 * time.Minute)
					if a := c.turn(); a.Code == 200 {
						answered++
					}
				}
			})
			_, all := mac.poolList()
			s.say("for another %d minutes the box shows no page: %d of %d turns of the old chat pass. The laptop says: %s", minutes, answered, minutes/5, strings.Join(all, ", "))
			var got Answered
			s.quietly(func() {
				var busy sync.WaitGroup
				for i := range 4 {
					w := mac.chat(fmt.Sprintf("work%d-%d", minutes, i), opus)
					w.pin = "m1"
					busy.Go(func() { w.turn() })
				}
				time.Sleep(20 * time.Second)
				got = mac.chat(fmt.Sprintf("new%d", minutes), opus).turn()
				busy.Wait()
			})
			s.say("four chats work on m1. A new one: %s", got.said())
		}
	}},
	{"the-pool-list-names-who-comes-next", virtual, func(s *Stage) {
		// sr status --why says that new sessions go to the first open account.
		for n, c := range []struct {
			words        string
			mine, theirs []*Account
		}{
			{"the box loses more, and sooner", []*Account{disliked("m")}, []*Account{liked("b")}},
			{"the laptop loses more, and sooner", []*Account{liked("m")}, []*Account{disliked("b")}},
			{"the box loses a little more", []*Account{{Name: "m", Week: 40, WeekRolls: hours(60)}}, []*Account{{Name: "b", Week: 30, WeekRolls: hours(50)}}},
			{"the box's week rolls a day earlier", []*Account{{Name: "m", Week: 40, WeekRolls: hours(100)}}, []*Account{{Name: "b", Week: 40, WeekRolls: hours(70)}}},
			{"a reset on the laptop ends tomorrow", []*Account{{Name: "m", Week: 60, WeekRolls: hours(140), Resets: []*Reset{{ID: "week_reset", Ends: hours(20)}}}, {Name: "m2", Week: 50, WeekRolls: hours(100)}}, []*Account{{Name: "b", Week: 40, WeekRolls: hours(80)}}},
			{"Codex: the box loses a little more", []*Account{{Name: "m", Codex: true, Week: 40, WeekRolls: hours(60)}}, []*Account{{Name: "b", Codex: true, Week: 30, WeekRolls: hours(50)}}},
		} {
			mac, box := s.lab.machine(fmt.Sprintf("mac%d", n)), s.lab.machine(fmt.Sprintf("box%d", n)).box()
			model := opus
			for i, m := range []*Machine{mac, box} {
				m.up()
				mine := [][]*Account{c.mine, c.theirs}[i]
				for _, a := range mine {
					a.Name += fmt.Sprint(n)
					if a.Codex {
						model = gpt
					}
				}
				m.hold(mine...)
			}
			mac.knows(box)
			time.Sleep(3 * time.Minute)
			first, all := mac.poolList()
			var a Answered
			s.quietly(func() { a = mac.chat(fmt.Sprintf("s%d", n), model).turn() })
			s.say("%s. The list: %s. A new chat goes to %s", c.words, strings.Join(all, ", "), a.By)
			if first != a.By {
				s.judge.broke(shownAsTold, "%s: the list of the pool names %s first, and a new chat goes to %s", c.words, first, a.By)
			}
			mac.leaves()
			box.leaves()
		}
	}},
	{"a-big-plan-takes-more-chats", virtual, func(s *Stage) {
		// Five hours of a Codex Pro account are fifteen times those of a Plus one, and five of a Claude Max 5x a quarter of a Max 20x.
		// Of two that lose as much, the one with less left goes first, and takes as many chats as it can pay for.
		s.table = true // they wait for each other, and this is about where they go
		s.mu.Lock()
		s.fault = func(string, int) Answer { return Answer{Slow: 3 * time.Minute} }
		s.mu.Unlock()
		for n, c := range []struct {
			codex bool
			plans [2]string
			words string
		}{
			{true, [2]string{"pro", "plus"}, "a Codex Pro and a Plus"},
			{true, [2]string{"plus", "plus"}, "two Codex Plus"},
			{false, [2]string{"", "max"}, "a Claude Max 20x and a Max 5x"},
			{false, [2]string{"", "pro"}, "a Claude Max 20x and a Pro"},
		} {
			model := map[bool]string{true: gpt, false: opus}[c.codex]
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			a := &Account{Name: fmt.Sprintf("a%d", n), Codex: c.codex, Plan: c.plans[0], Week: 20, WeekRolls: hours(100), Five: 30}
			b := &Account{Name: fmt.Sprintf("b%d", n), Codex: c.codex, Plan: c.plans[1], Week: 20, WeekRolls: hours(100), Five: 30}
			m.hold(a, b)
			time.Sleep(3 * time.Minute)
			on := map[string]int{}
			s.quietly(func() {
				var mu sync.Mutex
				var busy sync.WaitGroup
				for i := range 24 {
					c := m.chat(fmt.Sprintf("m%d-s%d", n, i), model)
					busy.Go(func() {
						time.Sleep(time.Duration(i) * 3 * time.Second)
						got := c.turn()
						mu.Lock()
						on[got.By]++
						mu.Unlock()
					})
				}
				busy.Wait()
			})
			s.say("%s, used alike. Of twenty-four chats that work at once the first takes %d and the second %d", c.words, on[a.Name], on[b.Name])
			m.leaves()
		}
	}},
	{"a-codex-pro-is-used-beside-plus-accounts", virtual, func(s *Stage) {
		// The owner, 2027-01-01: a Pro 200, which has no five-hour window, stood unused for weeks, and the Plus accounts beside it
		// ran into their limits. OpenAI resets them all at once, so their weeks end together. "if it looks like we're going to hit
		// the 5h limit and we have a lot of the week left, we want to be slamming into the" Pro.
		s.table = true
		s.mu.Lock()
		s.fault = func(string, int) Answer { return Answer{Slow: 3 * time.Minute} }
		s.mu.Unlock()
		for n, c := range []struct {
			words            string
			pro, plus, rolls float64
		}{
			{"all weeks have just begun", 0, 0, 167},
			{"15% of each Plus week are used and nothing of the Pro's", 0, 15, 150},
			{"a day is left, nobody has used much, and the Plus accounts need every window to use up their week", 0, 5, 26},
		} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			pro := &Account{Name: fmt.Sprintf("pro%d", n), Codex: true, Plan: "pro", Meters: weekFirst, Week: c.pro, WeekRolls: hours(c.rolls)}
			m.hold(pro)
			for i := range 3 {
				m.hold(&Account{Name: fmt.Sprintf("plus%d-%d", n, i), Codex: true, Plan: "plus", Week: c.plus, WeekRolls: hours(c.rolls), Five: 10, FiveRolls: hours(3)})
			}
			time.Sleep(3 * time.Minute)
			var onPro atomic.Int64
			s.quietly(func() {
				var busy sync.WaitGroup
				for i := range 12 {
					chat := m.chat(fmt.Sprintf("m%d-s%d", n, i), gpt)
					busy.Go(func() {
						time.Sleep(time.Duration(i) * 3 * time.Second)
						if chat.turn().By == pro.Name {
							onPro.Add(1)
						}
					})
				}
				busy.Wait()
			})
			s.say("%s. Of twelve chats that work at once the Pro takes %d, and three Plus accounts the others", c.words, onPro.Load())
			m.leaves()
		}
	}},
	{"many-subagents-begin-at-once", virtual, func(s *Stage) {
		// The small tests leave a burst of subagents on one machine to this story.
		// The owner, 2026-12-25: "honestly worth fixing this now". A daemon has just started, and dozens of subagents begin on
		// an account that is on its last day. Few turns ran side by side there then. Some of their turns went to other accounts and the
		// next ones back, and wrote the whole cache each time.
		m := s.lab.machine("mac")
		m.up()
		accounts := []*Account{{Name: "lastday", Week: 13, WeekRolls: hours(13)}, {Name: "a2", Week: 20, WeekRolls: hours(100)}, {Name: "a3", Week: 30, WeekRolls: hours(140)}, {Name: "a4", Week: 40, WeekRolls: hours(160)}}
		m.hold(accounts...)
		s.mu.Lock()
		s.fault = func(turn string, _ int) Answer {
			return Answer{Slow: time.Duration(3+12*drawn("lasts", turn)) * time.Second}
		}
		s.mu.Unlock()
		var busy sync.WaitGroup
		var mu sync.Mutex
		begin := func(kind string, n int, headers ...string) map[string][]Answered {
			turns := map[string][]Answered{}
			for i := range n {
				c := m.chat(fmt.Sprintf("%s-%d-", kind, i), opus, append(headers, "X-Claude-Code-Agent-Id", fmt.Sprintf("agent-%s-%d", kind, i))...)
				c.session = "s1"
				busy.Go(func() {
					time.Sleep(time.Duration(i) * 10 * time.Millisecond)
					for turn := 1; turn <= 6; turn++ {
						a := c.turn()
						for ; a.Code != 200; a = c.turn() {
							time.Sleep(time.Second) // the daemon starts anew
						}
						mu.Lock()
						turns[c.name] = append(turns[c.name], a)
						mu.Unlock()
						time.Sleep(time.Duration(1+4*drawn("tools", c.name, turn)) * time.Second)
					}
				})
			}
			return turns
		}
		tell := func(words string, turns map[string][]Answered) {
			on, left := map[string]bool{}, 0
			for _, all := range turns {
				on[all[0].By] = true
				for _, a := range all {
					if a.By != all[0].By {
						left++
					}
				}
			}
			s.say("%s begin on %d accounts, and %d of their turns are answered by another account than the first", words, len(on), left)
		}
		var work, first, second, forks map[string][]Answered
		s.quietly(func() {
			m.chat("s1", opus).turn()
			work = begin("work", 30)
			time.Sleep(20 * time.Second)
			m.restart()
			time.Sleep(2 * time.Second)
			first = begin("first", 46)
			time.Sleep(25 * time.Second)
			second = begin("second", 46)
			busy.Wait()
			time.Sleep(10 * time.Minute)
			forks = begin("fork", 46, "X-Claude-Code-Agent-Type", "fork")
			busy.Wait()
		})
		tell("thirty subagents, and a restart under them,", work)
		tell("forty-six right after it", first)
		tell("forty-six more soon after", second)
		tell("forty-six forks of one chat", forks)
	}},
}

// poolList is the daemon's list of the pool: the first open account, and all of them in its order.
func (m *Machine) poolList() (first string, all []string) {
	var list struct {
		Accounts []struct{ Pool, ID, Label, Standing string }
	}
	_, body := m.call("GET", "/_subrouter/budget.json", nil)
	must(json.Unmarshal(body, &list))
	for _, a := range list.Accounts {
		name := a.ID
		if label, _, is := strings.Cut(a.Label, "@"); is {
			name = label // Codex's accounts have another name inside
		}
		if a.Standing == "open" && first == "" {
			first = name
		}
		all = append(all, name+" "+a.Standing)
	}
	return first, all
}
