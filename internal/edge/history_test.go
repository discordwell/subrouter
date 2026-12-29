//go:build edge

package edge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

func init() { scenarios = append(scenarios, spent...) }

var spent = []Scenario{
	{"what-was-spent-is-known-after-a-restart", virtual, func(s *Stage) {
		// How fast an account spends its week, and how many tokens it took, come out of two files that the daemon writes now and
		// then. A restart writes what is left. When the power goes nothing does, and what is a few minutes old has to be there.
		mac := s.lab.machine("mac")
		mac.up()
		mac.hold(liked("a1"), &Account{Name: "copper", Codex: true, Week: 40})
		s.burn = 1.5
		c, x := mac.chat("s1", opus), mac.chat("x1", gpt)
		work := func() {
			for range 9 {
				c.turn()
				x.turn()
				time.Sleep(30 * time.Minute)
			}
		}
		knows := func(when string) {
			var burn struct {
				Meters []struct {
					Provider, Meter string
					Accounts        []struct {
						Windows map[string]struct{ Burn *float64 }
					}
				}
			}
			_, page := mac.call("GET", "/_subrouter/burn.json", nil)
			must(json.Unmarshal(page, &burn))
			for _, m := range burn.Meters {
				for _, a := range m.Accounts {
					if spends := a.Windows["6h"].Burn; m.Meter == "week" && spends != nil {
						s.say("%s, a %s account spends its week %.1f times as fast as it lasts", when, m.Provider, *spends)
					}
				}
			}
			var rows []struct {
				Provider   string
				Tokenomics map[string]struct{ Requests int }
			}
			mac.call("GET", "/_subrouter/usage-status?detail=1", nil)
			time.Sleep(time.Minute) // it counts behind the page
			_, page = mac.call("GET", "/_subrouter/usage-status?detail=1", nil)
			must(json.Unmarshal(page, &rows))
			for _, r := range rows {
				s.say("%s, a %s account took %d turns in 24 hours", when, r.Provider, r.Tokenomics["24h"].Requests)
			}
		}
		s.quietly(work)
		knows("after a few hours")
		s.quietly(func() { c.turn(); x.turn() })
		mac.restart()
		knows("after a restart")
		s.quietly(work)
		files := map[string][]byte{}
		for _, name := range []string{"usage-history.jsonl", "token-usage.jsonl"} {
			files[name] = must1(os.ReadFile(filepath.Join(mac.home, ".subrouter", name)))
		}
		mac.stop()
		for name, body := range files { // as they were when the power went
			must(os.WriteFile(filepath.Join(mac.home, ".subrouter", name), body, 0o600))
		}
		mac.start()
		knows("after a few more, and the power went")
	}},
}
