//go:build edge

package edge

import (
	"cmp"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/models"
)

// An unbidden request is one that a daemon sent to a provider by itself: no turn of a client stands in it.
type unbidden struct {
	at      time.Time
	account string
	what    string // its method, its address and, of a question, the model
	words   string // its headers and its body, without what differs each time
}

var (
	drawnWords = regexp.MustCompile(`((?:refresh_token|request_id|credit_id|grant_id)(?:":"|=))[^"&]*`)
	askedModel = regexp.MustCompile(`"model":"([^"]*)"`)
	itsMachine = regexp.MustCompile(`(X-Msh-(?:Device-\w+|Os-Version)): [^|\n]*`) // the computer that plays
	aDate      = regexp.MustCompile(`(20\d\d)-(\d\d)-(\d\d)`)                     // which a tape leaves out, and this one is a version
)

// byItself writes down a request without a turn. w.mu is held.
func (w *World) byItself(r *http.Request, at, came string, body []byte) {
	if turnID.Match(body) {
		return
	}
	u := unbidden{at: time.Now(), account: w.whose(r, body), what: r.Method + " " + at, words: string(body)}
	if r.URL.RawQuery != "" {
		u.what += "?" + r.URL.RawQuery
	}
	if model := askedModel.FindStringSubmatch(u.words); model != nil {
		u.what += ", asks " + chosen(model[1])
		if slices.Contains(w.unserved, model[1]) {
			u.what += " of a version that is not served"
		}
		u.words = strings.Replace(u.words, model[1], chosen(model[1]), 1)
	}
	if lines := strings.Split(itsMachine.ReplaceAllString(came, "$1"), "\n"); len(lines) > 2 { // the address and the host are in what
		u.words = strings.Join(lines[2:], " | ") + "\n    " + drawnWords.ReplaceAllString(u.words, "$1...")
	}
	u.words = strings.TrimSpace(aDate.ReplaceAllString(u.words, "$1.$2.$3"))
	w.unbidden = append(w.unbidden, u)
}

// only writes down what came of no request: a connection on which nothing was asked, or a name that nobody here has.
func (w *World) only(what string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.unbidden = append(w.unbidden, unbidden{at: time.Now(), account: "no account", what: what, words: "nothing is asked"})
}

// whose is the account whose login or key a request shows.
func (w *World) whose(r *http.Request, body []byte) string {
	if a := w.who(r); a != nil {
		return a.Name
	}
	for _, a := range w.accounts {
		if strings.Contains(string(body), a.refresh) {
			return a.Name
		}
	}
	switch key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); {
	case key == "" || strings.HasPrefix(key, "access-"):
		return "a login of Kimi or Grok"
	default:
		return key
	}
}

// distinct is what these requests say, each thing once and in order.
func distinct(all []unbidden, fits func(unbidden) bool, says func(unbidden) string) (said []string) {
	for _, u := range all {
		if fits(u) {
			said = append(said, says(u))
		}
	}
	slices.Sort(said)
	return slices.Compact(said)
}

// often says how often something was asked in a stretch of time. Where the daemon's own clocks alone decide it, that is a number.
// Else it is about so often, and the tape stands still when a turn comes a little sooner.
func often(n int, lasted time.Duration, exact bool) string {
	if exact || n == 0 || n < int(2*lasted.Hours()) {
		return fmt.Sprint(n)
	}
	each := lasted.Minutes() / float64(n)
	return fmt.Sprintf("every %g min", slices.MinFunc([]float64{0.5, 1, 2, 3, 5, 10, 15, 20, 30}, func(a, b float64) int { return cmp.Compare(max(a/each, each/a), max(b/each, each/b)) }))
}

var byItself = []Scenario{
	// With somebody's accounts only Claude Code and Codex call a provider, but for what stands on this tape. A line that comes, a
	// higher number or other words are for the owner to decide, and no detail of a change.
	{"what-the-daemon-asks-by-itself", virtual, func(s *Stage) {
		mac, box := s.lab.machine("mac").box(), s.lab.machine("box").box()
		kinds := []struct {
			words string
			at    *Machine
			*Account
		}{
			{"Claude, a plan", mac, &Account{Name: "c-plan", Week: 30, Fable: 20}},
			{"Claude, its week is used up until tomorrow", mac, &Account{Name: "c-spent", Week: 100, WeekRolls: hours(40)}},
			{"Claude, its usage page names no limit of Fable", mac, &Account{Name: "c-nameless", Week: 40, Silent: "Fable's limit"}},
			{"Claude, its usage page fails", mac, &Account{Name: "c-fails", Week: 40, Silent: "an error"}},
			{"Claude, its usage page puts everybody off with a 429", mac, &Account{Name: "c-putoff", Week: 40, NoUsage: true}},
			{"Claude, a token that is good for a year", mac, &Account{Name: "c-token", Week: 40, Setup: "sk-ant-oat01-" + strings.Repeat("meadow", 8)}},
			{"Claude, its organization is barred", mac, &Account{Name: "c-barred", Week: 40}},
			{"Claude, its login has ended", mac, &Account{Name: "c-ended", Week: 40, LoginFor: 5 * time.Hour}},
			{"Claude, a saved reset ends in the night", mac, &Account{Name: "c-reset", Week: 90, WeekRolls: hours(90), Resets: []*Reset{{ID: "week_0", Ends: in(0.25)}}}},
			{"Codex, a plan", box, &Account{Name: "x-plan", Codex: true, Week: 30, LoginFor: 9 * time.Hour}},
			{"Codex, its week is used up until tomorrow", box, &Account{Name: "x-spent", Codex: true, Week: 100, WeekRolls: hours(40)}},
			{"Codex, its week begins with its first turn", box, &Account{Name: "x-waits", Codex: true, Week: 40, Waits: true, WeekRolls: hours(5)}},
			{"Codex, its login has ended", box, &Account{Name: "x-ended", Codex: true, Week: 40, LoginFor: 5 * time.Hour}},
			{"Codex, its week is used up until tomorrow, and it keeps a credit", box, &Account{Name: "x-keeps", Codex: true, Week: 100, WeekRolls: hours(40), Resets: []*Reset{{ID: "credit_1", Ends: in(20)}}}},
			{"Codex, it holds a credit", box, &Account{Name: "x-holds", Codex: true, Week: 30, Resets: []*Reset{{ID: "credit_2", Ends: in(20)}}}},
			{"Codex, a credit ends in the night", box, &Account{Name: "x-credit", Codex: true, Week: 90, WeekRolls: hours(90), Resets: []*Reset{{ID: "credit_0", Ends: in(0.25)}}}},
		}
		s.quietly(func() {
			mac.up()
			box.up()
			for _, k := range kinds {
				k.at.hold(k.Account)
			}
			for i, v := range vendors {
				if v.name != "mine" && !slices.ContainsFunc(vendors[:i], func(other vendor) bool { return other.name == v.name }) {
					box.key(v, "a key of "+v.name)
				}
			}
			s.keys.logins = map[string]*signIn{"auth.kimi.com": {lasts: 15 * time.Minute}, "auth.x.ai": {lasts: time.Hour}}
			box.says("kimi", "login", "work")
			box.says("add", "grok")
			s.set("c-barred", func(a *Account) { a.Barred = true })
			s.set("c-ended", func(a *Account) { a.Dead = true })
			s.set("x-ended", func(a *Account) { a.Dead = true })
		})

		type part struct {
			exact  bool // nothing but the daemon's clocks decides when it asks
			lasted time.Duration
			asked  []unbidden
		}
		var parts []part
		var names []string
		first := len(s.unbidden)
		plays := func(name string, exact bool, play func()) {
			began, from := time.Now(), len(s.unbidden)
			s.quietly(play)
			names, parts = append(names, name), append(parts, part{exact, time.Since(began), s.unbidden[from:]})
		}
		plays("an hour in which chats work", false, func() {
			chats := []*Chat{mac.chat("s1", opus), mac.chat("s2", haiku), box.chat("x1", gpt)}
			for range 20 {
				for _, c := range chats {
					c.turn()
				}
				time.Sleep(3 * time.Minute)
			}
		})
		plays("a night of eight hours", true, func() { time.Sleep(8 * time.Hour) })
		plays("a quarter of an hour in which somebody looks", false, func() {
			for range 30 {
				mac.page()
				box.page()
				time.Sleep(30 * time.Second)
			}
		})
		plays("half an hour with three starts, once Anthropic refuses the two newest versions of Fable", true, func() {
			for _, m := range models.Versions(models.Fable)[:2] {
				s.unserved = append(s.unserved, m.ID)
			}
			for range 3 {
				box.restart()
				mac.restart()
				time.Sleep(10 * time.Minute)
			}
		})
		plays("half an hour in which the two machines know each other", false, func() {
			mac.knows(box)
			box.knows(mac)
			time.Sleep(28 * time.Minute)
		})
		plays("ten minutes in which one is silent", true, func() {
			s.lab.off(box, 10*time.Minute)
			time.Sleep(10 * time.Minute)
		})

		all, whole := s.unbidden[first:], func(unbidden) bool { return true }
		what := func(u unbidden) string { return u.what }
		whose := func(u unbidden) string {
			for _, k := range kinds {
				if k.Name == u.account {
					return k.words
				}
			}
			return u.account
		}
		clear(s.tape.reads) // they are all in here
		s.say("what it sends, and in whose name")
		for _, words := range distinct(all, whole, func(u unbidden) string { return u.words }) {
			s.say("  %s", words)
			for _, asks := range distinct(all, func(u unbidden) bool { return u.words == words }, what) {
				s.say("      %s", asks)
			}
		}
		s.say("how often: in %s", strings.Join(names, " | "))
		for _, account := range distinct(all, whole, whose) {
			s.say("%s", account)
			for _, asks := range distinct(all, func(u unbidden) bool { return whose(u) == account }, what) {
				var times []string
				for _, p := range parts {
					n := 0
					for _, u := range p.asked {
						if u.what == asks && whose(u) == account {
							n++
						}
					}
					times = append(times, often(n, p.lasted, p.exact))
				}
				s.say("  %s: %s", asks, strings.Join(times, " | "))
			}
		}
	}},
}
