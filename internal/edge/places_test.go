//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
		// srq pool --why says that new sessions go to the first open account.
		for n, c := range []struct {
			words        string
			mine, theirs []*Account
		}{
			{"the box loses more, and sooner", []*Account{disliked("m")}, []*Account{liked("b")}},
			{"the laptop loses more, and sooner", []*Account{liked("m")}, []*Account{disliked("b")}},
			{"the box loses a little more: the laptop's own counts double", []*Account{{Name: "m", Week: 40, WeekRolls: hours(60)}}, []*Account{{Name: "b", Week: 30, WeekRolls: hours(50)}}},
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
	{"a-sleeping-box-behind-an-edge", virtual, func(s *Stage) {
		// The edge of a hoster takes the connection for a box that sleeps, and nothing answers. A command starts the box.
		mac, _ := s.macAndBox([]*Account{{Name: "m1", Week: 100, WeekRolls: hours(90)}}, []*Account{liked("b1")})
		ran, asleep := 0, false
		mac.wakes = func() int {
			ran++
			time.Sleep(25 * time.Second)
			s.lab.mu.Lock()
			defer s.lab.mu.Unlock()
			for i := range s.lab.troubles {
				if t := &s.lab.troubles[i]; t.Err == errTakes && t.Ends.After(time.Now()) {
					t.Ends, asleep = time.Now(), false
				}
			}
			return 0
		}
		must(os.WriteFile(filepath.Join(mac.home, ".subrouter/peers-wake.json"), must1(json.Marshal(map[string]any{"version": 1, "peers": []any{map[string]any{"name": "box", "command": []string{"/usr/bin/wake", "box"}}}})), 0o600))
		time.Sleep(time.Minute)
		mac.chat("s0", opus).turn()
		for _, pin := range []string{"", "b1"} {
			time.Sleep(12 * time.Minute)
			asleep, ran = true, 0
			s.lab.lose(mac, "box", true)
			s.lab.closed(Trouble{To: "box", Err: errTakes}, time.Hour)
			time.Sleep(time.Minute)
			c := mac.chat("s-"+pin, opus)
			c.pin = pin
			var a Answered
			s.quietly(func() { a = c.turn() })
			s.say("the box sleeps behind an edge that takes connections. A new chat, pinned to %q: %s, within two minutes: %v. The command ran %d times, and the box is asleep: %v", pin, a.said(), a.Took < 2*time.Minute, min(ran, 3), asleep)
		}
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
