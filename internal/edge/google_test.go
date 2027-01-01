//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

func init() { scenarios = append(scenarios, googleStories...) }

// agySaid lays down what Google's program told a command on this machine last: more than any account here has, and one limit without a figure.
func (m *Machine) agySaid() {
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	must(os.WriteFile(filepath.Join(m.home, ".subrouter/agy-usage.json"), fmt.Appendf(nil,
		`{"read_at":%q,"asked_at":%[1]q,"limits":[{"id":"gemini-weekly","left_pct":70,"back_at":%q},{"id":"gemini-5h","back_at":%q},{"id":"3p-weekly","left_pct":90,"back_at":%[2]q},{"id":"3p-5h","left_pct":100,"back_at":%[3]q}]}`,
		at(0), at(90*time.Hour), at(4*time.Hour)), 0o600))
}

// named is whom a page of the daemon names, by its entries' fields id and pool.
func (m *Machine) named(path, list string) string {
	_, body := m.call("GET", path, nil)
	var page map[string]json.RawMessage
	must(json.Unmarshal(body, &page))
	var entries []struct {
		ID, Pool string
		Pools    []string
	}
	must(json.Unmarshal(page[list], &entries))
	var names []string
	for _, e := range entries {
		names = append(names, e.ID+" at "+strings.Join(append(e.Pools, strings.Fields(e.Pool)...), ", "))
	}
	slices.Sort(names)
	return strings.Join(names, "; ")
}

var googleStories = []Scenario{
	{"the-login-of-googles-program-takes-no-turn", virtual, func(s *Stage) {
		// It stands among the accounts, with more left than any of them, here and at the box.
		mac, box := s.macAndBox([]*Account{{Name: "m1", Week: 90, WeekRolls: hours(90)}}, []*Account{{Name: "b1", Codex: true, Week: 90, WeekRolls: hours(90)}})
		mac.agySaid()
		box.agySaid()
		time.Sleep(10 * time.Minute)
		mac.chat("s1", opus).turn()
		mac.chat("x1", gpt).turn()
		for _, m := range []*Machine{mac, box} {
			for _, page := range [][2]string{{"/_subrouter/pool.json", "rows"}, {"/_subrouter/budget.json", "accounts"}} {
				s.say("%s has in %s: %s", m.name, page[0], m.named(page[0], page[1]))
			}
		}
		s.set("m1", func(a *Account) { a.Week = 100 })
		s.set("b1", func(a *Account) { a.Week = 100 })
		mac.settle()
		box.settle()
		s.say("every account is used up, and Google's is not")
		mac.chat("s2", opus).turn()
		mac.chat("x2", gpt).turn()
		for _, command := range [][]string{{"status"}, {"status", "agy"}, {"plot"}, {"reset"}} {
			s.say("$ sr %s\n%s", strings.Join(command, " "), regexp.MustCompile(` +\n`).ReplaceAllString(mac.says(command...), "\n"))
		}
	}},
}
