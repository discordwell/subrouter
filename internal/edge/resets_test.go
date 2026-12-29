//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A fate is what comes over the saved resets of one machine's accounts, and how often each is to be used by its owner's rules
// (docs/design/rulings.tsv).
type fate struct {
	words     string
	uses      string // how often each reset is used, in the order in which the accounts hold them
	why       string // the rule
	hold      []*Account
	env       []string
	model     string         // of its three chats, opus if nothing else is said
	pace      float64        // percent of a week that the chats use in an hour
	lasts     float64        // hours
	pin       string         // the account that the chats name
	alone     bool           // nobody looks at the usage page
	idle      bool           // nobody works
	meanwhile func(*Machine) // once the chats have run for a minute
}

const unasked = "nothing is spent unasked"

// fates plays each on a machine of its own, one after the other, and says what the providers' books hold in the end.
func (s *Stage) fates(all []fate) {
	made := time.Now()
	for n, f := range all {
		for _, a := range f.hold { // the times in the table are from its beginning
			late := time.Since(made)
			a.WeekRolls = a.WeekRolls.Add(late)
			for _, r := range a.Resets {
				r.Ends = r.Ends.Add(late)
			}
			if !a.Cools.IsZero() {
				a.Cools = a.Cools.Add(late)
			}
		}
		var said string
		s.quietly(func() { said = s.fate(n, f) })
		s.say("%s: %s", f.words, said)
	}
}

func (s *Stage) fate(n int, f fate) string {
	m := s.lab.machine(fmt.Sprintf("m%d", n), f.env...)
	m.up()
	for _, a := range f.hold {
		a.Name += fmt.Sprint(n)
	}
	m.hold(f.hold...)
	if !f.alone {
		s.watch(m)
	}
	if f.model == "" {
		f.model = opus
	}
	chats, pause := 3, 5*time.Minute
	s.mu.Lock()
	s.burn, s.five = f.pace*pause.Hours()/float64(chats), 5
	s.mu.Unlock()
	if f.idle {
		chats = 0
	}
	began := time.Now()
	var mu sync.Mutex
	turns, refused, moves, slowest, last := 0, 0, 0, time.Duration(0), make([]string, chats)
	var busy sync.WaitGroup
	for i := range chats {
		c := m.chat(fmt.Sprintf("m%d-s%d", n, i), f.model)
		if f.pin != "" {
			c.pin = f.pin + fmt.Sprint(n)
		}
		busy.Go(func() {
			time.Sleep(time.Duration(7+20*i) * time.Second) // never at the same moment as somebody who looks at the page
			for time.Since(began).Hours() < f.lasts {
				a := c.turn()
				mu.Lock()
				if turns++; a.Code != 200 {
					refused++
				} else {
					if last[i] != "" && a.By != last[i] {
						moves++
					}
					last[i], slowest = a.By, max(slowest, a.Took)
				}
				mu.Unlock()
				time.Sleep(pause)
			}
		})
	}
	if f.meanwhile != nil {
		time.Sleep(time.Minute)
		f.meanwhile(m)
	}
	busy.Wait()
	time.Sleep(time.Until(began.Add(time.Duration(f.lasts * float64(time.Hour)))))
	m.leaves()
	var uses, when []string
	for _, a := range f.hold {
		if len(a.Resets) > 0 {
			uses = append(uses, a.used())
		}
		for _, r := range a.Resets {
			for _, at := range r.Claimed {
				when = append(when, fmt.Sprintf("%s of %s after %s, %s before it ends", r.ID, a.Name, about(at.Sub(began)), about(r.Ends.Sub(at))))
			}
		}
	}
	if got := strings.Join(uses, " "); got != f.uses {
		promise := resetOnceNeverLapses
		if f.why == unasked {
			promise = nothingSpentUnasked
		}
		s.judge.broke(promise, "%s: used %s, and not %s: %s", f.words, got, f.uses, f.why)
	}
	if len(when) == 0 {
		when = []string{"nothing used"}
	}
	for _, a := range f.hold {
		if len(a.claims) > len(when) || len(a.claims) > 0 && when[0] == "nothing used" {
			when = append(when, a.requests())
		}
	}
	log, _ := os.ReadFile(m.log.Name())
	if aloud := strings.Count(string(log), "a saved reset is about to expire and is not claimed"); aloud > 0 {
		when = append(when, fmt.Sprintf("said aloud %d times", aloud))
	}
	if f.idle {
		return strings.Join(when, ", ")
	}
	return fmt.Sprintf("%s. %d of %d turns refused, %d moves, now on %s, none slower than %d s", strings.Join(when, ", "), refused, turns, moves, strings.Join(last, " "), int(slowest.Seconds())+1)
}

// inside is the name by which the daemon knows an account of Codex.
func (m *Machine) inside(a *Account) string {
	var rows []struct{ ID, Label string }
	_, body := m.call("GET", "/_subrouter/usage-status", nil)
	_ = json.Unmarshal(body, &rows)
	for _, r := range rows {
		if strings.HasPrefix(r.Label, a.Name+"@") {
			return r.ID
		}
	}
	return a.Name
}

// requests is what the provider was asked for an account's resets, when that is not one request for each that was used.
func (a *Account) requests() string {
	names, said := map[string]int{}, []string{}
	for _, c := range a.claims {
		if names[c.request] == 0 {
			names[c.request] = len(names) + 1
		}
		said = append(said, fmt.Sprintf("%s to request %d after %d seconds", c.what, names[c.request], int(c.at.Sub(a.claims[0].at).Round(5*time.Second).Seconds())))
	}
	return fmt.Sprintf("%s was asked %d times: %s", a.Name, len(a.claims), strings.Join(said, ", "))
}

// about is a time to five minutes.
func about(d time.Duration) string {
	d = d.Round(5 * time.Minute)
	return fmt.Sprintf("%dh%02d", int(d.Hours()), int(d.Minutes())%60)
}

func reset(id string, ends float64) *Reset {
	return &Reset{ID: id, Ends: time.Now().Add(time.Duration(ends * float64(time.Hour)))}
}

func endless(id string) *Reset { return &Reset{ID: id, Endless: true, Ends: hours(3000)} }

// one is an account whose week is nearly used up.
func one(rolls float64, held ...*Reset) *Account {
	return &Account{Name: "a", Week: 90, WeekRolls: hours(rolls), Resets: held}
}

func codexOne(rolls float64, held ...*Reset) *Account {
	a := one(rolls, held...)
	a.Codex = true
	return a
}

// plenty is accounts that have most of their week, which rolls after everybody else's.
func plenty(count int) (all []*Account) {
	for i := range count {
		all = append(all, &Account{Name: fmt.Sprintf("p%c", 'a'+i), Week: 1, WeekRolls: hours(160)})
	}
	return all
}

// answered is an account with two resets, whose first claim comes when its week is used up or in the last hour of the first
// reset, and is answered like this.
func answered(codex, last bool, words, uses string, answers ...ClaimAnswer) fate {
	a := one(100, reset("reset_0", 30), reset("reset_1", 60))
	a.Codex, a.NextClaims = codex, answers
	f := fate{hold: only(a), uses: uses, pace: 10, lasts: 3}
	what := "the week is used up"
	if last {
		what, f.pace = "the last hour", 0.6
		a.Week, a.Resets[0].Ends = 30, reset("", 2).Ends
	}
	if f.words = "Claude, "; codex {
		f.words, f.model = "Codex, ", gpt
		if last {
			a.Week = 70 // it is ahead of its pace, so a credit adds something
		}
	}
	f.words += what + ", and the claim is answered " + words
	return f
}

func only(accounts ...*Account) []*Account { return accounts }

var resets = []Scenario{
	{"what-uses-up-a-saved-reset", long, func(s *Stage) {
		fableOne := func(held ...*Reset) *Account {
			a := one(100, held...)
			a.Week, a.Fable = 60, 80
			return a
		}
		forFable := func(r *Reset) *Reset { r.Fable = true; return r }
		clears := func(r *Reset, what ...string) *Reset { r.Clears = what; return r }
		s.fates([]fate{
			{words: "the week is used up four days before it rolls", uses: "1", hold: only(one(100, reset("week_reset", 500))), pace: 5, lasts: 5},
			{words: "the same, and the daemon was restarted half an hour before", uses: "1", hold: only(one(100, reset("week_reset", 500))), pace: 5, lasts: 5, meanwhile: func(m *Machine) { time.Sleep(90 * time.Minute); m.restart() }},
			{words: "the same for Codex", uses: "1", hold: only(codexOne(100, reset("credit", 500))), model: gpt, pace: 5, lasts: 5},
			{words: "it is used up 20 hours before it rolls", uses: "0", why: "no claim within a day of the roll (2026-11-24)", hold: only(one(22, reset("week_reset", 500))), pace: 5, lasts: 6},
			{words: "the same for Codex", uses: "0", why: "no claim within a day of the roll (2026-11-24)", hold: only(codexOne(22, reset("credit", 500))), model: gpt, pace: 5, lasts: 6},
			{words: "it is used up 20 hours before it rolls, and the reset ends ten hours after that", uses: "1", why: "less is lost on that side of the roll (2026-12-23)", hold: only(one(22, reset("week_reset", 32))), pace: 5, lasts: 6},
			{words: "it is used up 20 hours before it rolls, and the reset ends 30 hours after that", uses: "1", why: "the chats can spend a week in 20 hours, and may not be there later (2026-12-23)", hold: only(one(22, reset("week_reset", 52))), pace: 5, lasts: 6},
			{words: "it is used up, and the reset ends before it rolls", uses: "1", hold: only(one(22, reset("week_reset", 12))), pace: 5, lasts: 6},
			{words: "it is used up while eleven others have most of theirs, and little is used", uses: "0", why: "only when the pool spends faster than its budget lasts (2026-11-22)", hold: append(only(one(100, reset("week_reset", 3000))), plenty(11)...), pace: 3, lasts: 5},
			{words: "Fable is used up, and the reset is one for Fable", uses: "1", hold: only(fableOne(forFable(reset("fable_reset", 2000)))), model: fable, pace: 5, lasts: 5},
			{words: "Fable is used up, and the reset is one for the week", uses: "0", why: "only with under 1% left on the meter that it gives back (2026-11-23)", hold: only(fableOne(reset("week_reset", 500))), model: fable, pace: 5, lasts: 4},
			{words: "the week is used up, and the reset is one for Fable", uses: "0", why: "it would give back nothing", hold: only(one(100, forFable(reset("fable_reset", 2000)))), pace: 5, lasts: 4},
			{words: "the week is used up, and one for Fable stands behind the one for the week", uses: "1 0", hold: only(one(100, reset("week_reset", 500), forFable(reset("fable_reset", 2000)))), pace: 5, lasts: 5},
			{words: "the reset gives back a limit that nobody knows", uses: "0", why: "a kind that is not known is never claimed (PATCHES 91.1)", hold: only(one(100, clears(reset("some_reset", 500), "seven_day_cowork"))), pace: 5, lasts: 4},
			{words: "Anthropic has paused the reset", uses: "0", hold: only(one(100, &Reset{ID: "week_reset", Paused: true, Ends: in(20)})), pace: 5, lasts: 4},
			{words: "Anthropic has paused the reset, and lets it go after three hours", uses: "1", hold: only(one(100, &Reset{ID: "week_reset", Paused: true, Ends: in(20)})), pace: 5, lasts: 4, meanwhile: func(m *Machine) {
				time.Sleep(3 * time.Hour)
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Resets[0].Paused = false })
			}},
			{words: "Anthropic lets resets cool down for three hours", uses: "1", hold: only(func() *Account {
				a := one(100, reset("week_reset", 500))
				a.Cools = time.Now().Add(3 * time.Hour)
				return a
			}()), pace: 5, lasts: 4},
			{words: "one reset is good for two, and the week is used up twice", uses: "2", hold: only(one(100, &Reset{ID: "week_reset", Count: 2, Ends: in(20)})), pace: 20, lasts: 7},
			{words: "only the five hours are used up", uses: "0", hold: only(&Account{Name: "a", Week: 30, Five: 99.9, WeekRolls: hours(100), Resets: []*Reset{reset("week_reset", 500)}}), pace: 1, lasts: 2},
			{words: "the week is used up twice in a day", uses: "1 1", hold: only(one(100, reset("week_reset_0", 500), reset("week_reset_1", 600))), pace: 20, lasts: 7},
			{words: "Codex, and it is used up 33 hours before it rolls", uses: "0", why: "a claim must add a quarter of a week (PATCHES 94.2)", hold: only(codexOne(35, reset("credit", 500))), model: gpt, pace: 5, lasts: 4},
			{words: "Codex, and it is used up 50 hours before it rolls", uses: "1", hold: only(codexOne(52, reset("credit", 500))), model: gpt, pace: 5, lasts: 4},
			{words: "Codex, and the credit is of a kind that nobody knows", uses: "0", why: "a kind that is not known is never claimed (PATCHES 91.1)", hold: only(codexOne(100, &Reset{ID: "credit", Type: "codex_something", Ends: in(20)})), model: gpt, pace: 5, lasts: 4},
			{words: "it is used up on an account that is kept for pinned sessions, by one of those", uses: "0", why: "such an account's resets are its owner's own (PATCHES 98)", hold: only(one(100, reset("week_reset", 50))), env: []string{"SUBROUTER_PIN_ONLY_ACCOUNTS=a23"}, pin: "a", pace: 5, lasts: 5},
			{words: "it is used up, and nobody says when the reset ends", uses: "1", hold: only(one(100, endless("week_reset"))), pace: 5, lasts: 5},
			{words: "the same for Codex", uses: "1", hold: only(codexOne(100, endless("credit"))), model: gpt, pace: 5, lasts: 5},
			{words: "it is used up 20 hours before it rolls, the reset ends 61 hours after that, and little is used", uses: "0", why: "then there are two days to use the whole thing and not half a day (2026-12-21)", hold: only(one(22, reset("week_reset", 83))), pace: 2, lasts: 6},
		})
	}},
	{"the-last-hour-of-a-saved-reset", long, func(s *Stage) {
		at := func(week, rolls float64, codex bool, held ...*Reset) *Account {
			return &Account{Name: "a", Codex: codex, Week: week, WeekRolls: hours(rolls), Resets: held}
		}
		s.fates([]fate{
			{words: "a third of the week is used", uses: "1", hold: only(at(30, 100, false, reset("week_reset", 4))), pace: 0.6, lasts: 5},
			{words: "a third is used, and nobody works or looks", uses: "1", hold: only(at(30, 100, false, reset("week_reset", 4))), idle: true, alone: true, lasts: 5},
			{words: "nothing is used", uses: "0", why: "a claim must add 1% (PATCHES 142)", hold: only(at(0, 100, false, reset("week_reset", 4))), idle: true, lasts: 5},
			{words: "the week rolls half an hour before the end, and nobody works", uses: "0", why: "the roll gives the week back free", hold: only(at(70, 3, false, reset("week_reset", 4))), idle: true, lasts: 5},
			{words: "the week rolls half an hour before the end, and three chats work", uses: "1", why: "what was used since the roll comes back", hold: only(at(70, 3, false, reset("week_reset", 4))), pace: 20, lasts: 5},
			{words: "two end together, and the second one lasts", uses: "1 0", hold: only(at(30, 100, false, reset("week_reset_0", 4), reset("week_reset_1", 400))), pace: 0.6, lasts: 6},
			{words: "two end in the same hour", uses: "1 1", hold: only(at(30, 100, false, reset("week_reset_0", 4), reset("week_reset_1", 4.5))), pace: 15, lasts: 6},
			{words: "a third of Fable is used, and the reset is one for Fable", uses: "1", hold: only(func() *Account {
				a := at(30, 100, false, reset("fable_reset", 4))
				a.Fable, a.Resets[0].Fable = 30, true
				return a
			}()), model: fable, pace: 0.6, lasts: 5},
			{words: "a third of the week is used but nothing of Fable, and the reset is one for Fable", uses: "0", why: "a claim must add 1% (PATCHES 142)", hold: only(func() *Account {
				a := at(30, 100, false, reset("fable_reset", 4))
				a.Resets[0].Fable = true
				return a
			}()), pace: 0.6, lasts: 5},
			{words: "Codex, and more is used than time has gone by", uses: "1", hold: only(at(70, 100, true, reset("credit", 4))), model: gpt, pace: 0.6, lasts: 5},
			{words: "Codex, and less is used than time has gone by", uses: "0", why: "a credit on an account behind its pace is let go (PATCHES 142)", hold: only(at(10, 20, true, reset("credit", 4))), model: gpt, pace: 0.6, lasts: 5},
			{words: "on an account that is kept for pinned sessions", uses: "0", why: "such an account's resets are its owner's own (PATCHES 98)", hold: only(at(30, 100, false, reset("week_reset", 4))), env: []string{"SUBROUTER_PIN_ONLY_ACCOUNTS=a11"}, idle: true, lasts: 5},
			{words: "its login has ended", uses: "0", hold: only(at(30, 100, false, reset("week_reset", 4))), idle: true, lasts: 5, meanwhile: func(m *Machine) { m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Dead = true }) }},
			{words: "somebody uses it in Claude itself, two hours before", uses: "1", why: "it is gone", hold: only(at(30, 100, false, reset("week_reset", 4))), pace: 0.6, lasts: 5, meanwhile: func(m *Machine) {
				time.Sleep(2 * time.Hour)
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Resets[0].Claimed, a.Week = []time.Time{time.Now()}, 0 })
			}},
			{words: "one that lasts stands before it", uses: "0 0", why: "Anthropic lets nobody use another than the first", hold: only(at(30, 100, false, reset("lasts", 400), reset("ends", 4))), idle: true, lasts: 5},
			{words: "the usage page says nothing of resets for the last two hours", uses: "1", hold: only(at(30, 100, false, reset("week_reset", 4))), pace: 0.6, lasts: 5, meanwhile: func(m *Machine) {
				time.Sleep(2 * time.Hour)
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Silent = "nothing" })
			}},
			{words: "Codex, and the usage page says nothing of credits for the last two hours", uses: "1", hold: only(at(70, 100, true, reset("credit", 4))), model: gpt, pace: 0.6, lasts: 5, meanwhile: func(m *Machine) {
				time.Sleep(2 * time.Hour)
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Silent = "nothing" })
			}},
			{words: "the usage page calls the resets unavailable for the last two hours", uses: "1", hold: only(at(30, 100, false, reset("week_reset", 4))), pace: 0.6, lasts: 5, meanwhile: func(m *Machine) {
				time.Sleep(2 * time.Hour)
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Silent = "unavailable" })
			}},
			{words: "the usage page calls the resets unavailable for the 40 minutes in which the last hour begins", uses: "1", hold: only(at(30, 100, false, reset("week_reset", 4))), pace: 0.6, lasts: 5, meanwhile: func(m *Machine) {
				time.Sleep(170 * time.Minute)
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Silent = "unavailable" })
				time.Sleep(40 * time.Minute)
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Silent = "" })
			}},
			{words: "a new one comes for the account three hours before its end", uses: "1", hold: only(at(30, 100, false)), pace: 0.6, lasts: 5, meanwhile: func(m *Machine) {
				time.Sleep(time.Hour)
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Resets = append(a.Resets, reset("week_reset", 3)) })
			}},
			{words: "twelve accounts on one machine, whose resets end together", uses: strings.TrimSpace(strings.Repeat("1 ", 12)), hold: func() (all []*Account) {
				for i := range 12 {
					a := at(30, 100, false, reset(fmt.Sprintf("week_reset_%d", i), 4))
					a.Name = fmt.Sprintf("a%c", 'a'+i)
					all = append(all, a)
				}
				return
			}(), pace: 0.6, lasts: 5},
		})
	}},
	{"one-credit-ends-as-another-comes", virtual, func(s *Stage) {
		// OpenAI's usage page counts the same one as before, and only a list of its own says when each ends. The daemon asks for that
		// when the count contradicts what it knows, and not every hour, since each request goes out in Codex's name.
		after := func(words string, lasts float64, play func(m *Machine, next func(ends float64))) fate {
			a := codexOne(100, reset("first", 2))
			a.Week = 30 // behind its pace, so nobody uses the first one
			return fate{words: words, uses: "0 1", hold: only(a), model: gpt, pace: 0.6, lasts: lasts, meanwhile: func(m *Machine) {
				play(m, func(ends float64) {
					m.lab.set(a.Name, func(a *Account) { a.Week, a.Resets = 70, append(a.Resets, reset("next", ends)) })
				})
			}}
		}
		ended := func(m *Machine) { time.Sleep(time.Until(m.accounts()[0].Resets[0].Ends)) }
		s.fates([]fate{
			after("while chats work", 5, func(m *Machine, next func(float64)) {
				ended(m)
				next(2.5)
			}),
			after("and the next two questions for the list fail", 7, func(m *Machine, next func(float64)) {
				ended(m)
				m.lab.set(m.accounts()[0].Name, func(a *Account) { a.FailedLists = 2 })
				next(4.5)
			}),
			after("while the lid is closed", 7, func(m *Machine, next func(float64)) {
				time.Sleep(time.Hour)
				next(5.5)
				m.lid(4 * time.Hour)
			}),
		})
	}},
	{"when-a-saved-reset-is-used", virtual, func(s *Stage) {
		// Three rules that a push has to see. The tables below take too long for one.
		empty := &Account{Name: "a", Week: 100, WeekRolls: hours(120), Resets: []*Reset{reset("week_reset", 72)}}
		s.fates([]fate{
			{words: "it is used up 20 hours before it rolls", uses: "0", why: "a week that comes back in hours is worth more than a reset that lasts for days (the owner, 2026-11-24)", hold: only(one(22, reset("week_reset", 500))), pace: 15, lasts: 1.2},
			{words: "Codex, and of its two credits the one that is named last ends first", uses: "0 1", hold: only(codexOne(100, reset("lasts", 600), reset("ends", 48))), model: gpt, pace: 15, lasts: 1.2},
			{words: "nobody works on the empty account that holds it, and the other one runs out", uses: "1", hold: only(empty, &Account{Name: "b", Week: 70, WeekRolls: hours(130)}), pace: 25, lasts: 2},
		})
	}},
	{"no-reset-is-used-unasked", virtual, func(s *Stage) {
		// Each would be used at once by a machine that somebody has told to use them: for a week that is used up, or in its last hour.
		var all []fate
		for _, setting := range []struct{ words, value string }{{"nobody has told the machine to use resets", ""}, {"it may not use resets", "0"}} {
			for _, codex := range []bool{false, true} {
				a, b := one(100, reset("reset_0", 60)), one(100, reset("reset_0", 1.2))
				a.Codex, b.Codex, b.Week = codex, codex, 70
				words, model := setting.words, opus
				if codex {
					words, model = "Codex, and "+words, gpt
				}
				env := []string{"SUBROUTER_AUTO_RESET=" + setting.value}
				all = append(all, fate{words: words + ": the week is used up", uses: "0", why: unasked, hold: only(a), env: env, model: model, pace: 15, lasts: 1.2},
					fate{words: words + ": the last hour of a reset", uses: "0", why: unasked, hold: only(b), env: env, idle: true, lasts: 1.5})
			}
		}
		s.fates(all)
	}},
	{"what-a-claim-is-answered", long, func(s *Stage) {
		var all []fate
		for _, codex := range []bool{false, true} {
			for _, last := range []bool{false, true} {
				if !last || !codex { // a credit that OpenAI refuses in its last hour has a story of its own
					all = append(all, answered(codex, last, "429, and to come again in 20 seconds", "1 0", ClaimAnswer{Status: 429, After: 20 * time.Second}),
						answered(codex, last, "429 twice, without a time", "1 0", ClaimAnswer{Status: 429}, ClaimAnswer{Status: 429}),
						answered(codex, last, "429 six times", map[bool]string{false: "0 0", true: "1 0"}[last], slices.Repeat([]ClaimAnswer{{Status: 429}}, 6)...))
				}
				if !last { // so has a 500 in the last hour
					all = append(all, answered(codex, last, "500, and nothing is used", "0 0", ClaimAnswer{Status: 500}))
				}
				if !codex {
					refused := map[bool]string{false: "0 0", true: "1 0"}[last] // a no holds the next claim back, but for the last hour (PATCHES 160.2)
					all = append(all, answered(codex, last, "that it has to cool down", refused, ClaimAnswer{Result: "cooldown"}),
						answered(codex, last, "that the account is not at a limit", refused, ClaimAnswer{Result: "not_limited"}),
						answered(codex, last, "that it is used already", "0 0", ClaimAnswer{Result: "already_used"}))
				}
				for _, lost := range []bool{false, true} { // no other claim follows a claim whose answer was lost, though the page still shows a spent week
					late := answered(codex, last, map[bool]string{false: "at once", true: "with a connection that closes"}[lost]+", and the usage page shows the old figures for 25 minutes more", "1 0", ClaimAnswer{Lost: lost})
					late.hold[0].Behind = 25 * time.Minute
					late.hold = append(late.hold, plenty(1)...) // which takes the chats meanwhile
					late.hold[1].Codex, late.idle = codex, last // else a chat's answer tells what the claim gave back
					all = append(all, late)
				}
				all = append(all, answered(codex, last, "after ten seconds", "1 0", ClaimAnswer{Slow: 10 * time.Second}),
					answered(codex, last, "after 100 seconds, when nobody listens any more", "1 0", ClaimAnswer{Slow: 100 * time.Second}))
				if !codex {
					mute := answered(codex, last, "at once, and the usage page names no resets for 40 minutes more", "1 0")
					mute.hold[0].MuteAfterClaim = 40 * time.Minute
					all = append(all, mute)
				}
			}
		}
		s.fates(all)
	}},
	{"a-claim-without-an-answer-holds-back-no-other-reset", long, func(s *Stage) {
		// Every claim in the last hour of the first reset fails, until it has ended. The second one is good for longer.
		var all []fate
		for _, codex := range []bool{false, true} {
			for _, last := range []bool{false, true} {
				f := answered(codex, true, "500 until the reset has ended", "0 1", slices.Repeat([]ClaimAnswer{{Status: 500}}, 20)...)
				if f.lasts = 7; last {
					f.words += ". Then the last hour of the second one comes"
					f.hold[0].Resets[1].Ends = reset("", 6).Ends
				} else {
					f.words += ". Then the week is used up"
				}
				f.meanwhile = func(m *Machine) {
					time.Sleep(2 * time.Hour)
					m.lab.set(m.accounts()[0].Name, func(a *Account) { a.NextClaims = nil })
					if time.Sleep(time.Hour); !last {
						m.lab.set(m.accounts()[0].Name, func(a *Account) { a.Week = 100 })
					}
				}
				all = append(all, f)
			}
		}
		s.fates(all)
	}},
	{"a-provider-fails-for-most-of-the-last-hour-of-a-reset", virtual, func(s *Stage) {
		// Each of its answers takes a moment, as in life, so a request goes out a little after its try began.
		s.claiming = func(string) time.Duration { return 300 * time.Millisecond }
		fails := slices.Repeat([]ClaimAnswer{{Status: 500}}, 4)
		s.fates([]fate{answered(false, true, "500 four times", "1 0", fails...), answered(true, true, "500 four times", "1 0", fails...)})
	}},
	{"the-usage-pages-get-slow-in-the-evening", virtual, func(s *Stage) {
		// A slow reading is a reading: what is used with a quick page is used with this one, and at the same time.
		evening := func(words string, takes int, a *Account) fate {
			f := fate{words: fmt.Sprintf("Claude, %s, and a page takes %d seconds", words, takes), uses: "1", hold: only(a), pace: 10, lasts: 3}
			if a.Codex {
				f.words, f.model = "Codex"+f.words[len("Claude"):], gpt
			}
			f.meanwhile = func(m *Machine) {
				time.Sleep(20 * time.Minute)
				m.lab.set(m.accounts()[0].Name, func(a *Account) {
					if a.SlowUsage = time.Duration(takes) * time.Second; a.Resets == nil {
						a.Week, a.Resets = 95, []*Reset{reset("week_reset", 2)} // which only the page tells, since nobody works
					}
				})
			}
			return f
		}
		comes, ends := evening("the last hour of a reset that comes in that evening", 25, one(100)), evening("the last hour of a credit", 20, codexOne(100, reset("credit", 2.5)))
		comes.idle, ends.idle = true, true
		between := evening("the week is used up, and the claim takes 20 seconds more", 25, one(100, reset("week_reset", 500)))
		between.hold[0].NextClaims = []ClaimAnswer{{Slow: 20 * time.Second}}
		s.fates([]fate{
			evening("the week is used up", 12, one(100, reset("week_reset", 500))),
			evening("the week is used up", 20, codexOne(100, reset("credit", 500))),
			between, // two chats come while the reset is being used, and wait for it
			comes,
			ends,
		})
		s.waited(s.lab.machines...)
	}},
	{"a-usage-page-takes-long-or-never-comes", virtual, func(s *Stage) {
		// Four chats meet the limit of an account with a reset, and somebody asks for the newest figures every ten seconds.
		// The judge holds that each page is asked for once at a time.
		for n, takes := range []time.Duration{25 * time.Second, time.Hour, 25 * time.Second, time.Hour} {
			m, a := s.lab.machine(fmt.Sprintf("m%d", n)), one(100, reset("week_reset", 500))
			m.up()
			a.Name, a.Codex = fmt.Sprintf("a%d", n), n >= 2
			m.hold(a)
			model, whose, words, told := opus, "Anthropic", "takes 25 seconds", false
			if a.Codex {
				model, whose = gpt, "OpenAI"
			}
			if takes == time.Hour {
				words = "never comes"
			}
			s.quietly(func() {
				var chats []*Chat
				for i := range 4 {
					chats = append(chats, m.chat(fmt.Sprintf("m%d-s%d", n, i), model))
					chats[i].turn()
				}
				time.Sleep(31 * time.Minute) // a claim goes by no older reading of the resets
				s.set(a.Name, func(a *Account) { a.SlowUsage, a.Week, a.asked = takes, 100, 0 })
				end := time.Now().Add(30 * time.Minute)
				var all sync.WaitGroup
				for _, c := range chats {
					all.Go(func() {
						for ; time.Now().Before(end); time.Sleep(30 * time.Second) {
							c.turn()
						}
					})
				}
				for ; time.Now().Before(end); time.Sleep(10 * time.Second) {
					all.Go(func() { m.call("GET", "/_subrouter/usage-status?refresh=1", nil) })
					_, page := m.call("GET", "/_subrouter/usage-status?snapshot=1", nil)
					told = told || strings.Contains(string(page), "a claim waits for a page of its provider since")
				}
				all.Wait()
			})
			if takes == time.Hour && a.asked > 17 { // a page that comes at once is read every two minutes
				s.judge.broke(nothingSpentUnasked, "the usage page of %s never comes, and it is asked for %d times in half an hour", whose, a.asked)
			}
			s.say("the usage page of %s %s, and the reset is used %s times. sr status says that a claim waits for a page: %v", whose, words, a.used(), told)
			s.waited(m)
			m.leaves()
		}
	}},
	{"he-uses-a-saved-reset-himself", virtual, func(s *Stage) {
		s.byHand([]hand{
			{words: "the week is used up", commands: "a", hold: &Account{Week: 100}},
			{words: "a twentieth of the week is left", commands: "a", hold: &Account{Week: 95}},
			{words: "half the week is left", commands: "a; a --yes", hold: &Account{Week: 50}},
			{words: "the week rolls within a day", commands: "a; a --yes", hold: &Account{Week: 100, WeekRolls: hours(20)}},
			{words: "he only asks", commands: "a --dry-run", uses: "0 0", hold: &Account{Week: 100}},
			{words: "he mistypes the name", commands: "b", uses: "0 0", hold: &Account{Week: 100}},
			{words: "Anthropic fails, and he sends it again", commands: "a; a", hold: &Account{Week: 100, NextClaims: []ClaimAnswer{{Status: 500}}}},
			{words: "Anthropic is busy for 20 seconds", commands: "a", hold: &Account{Week: 100, NextClaims: []ClaimAnswer{{Status: 429, After: 20 * time.Second}}}},
			{words: "nobody may read the usage page", commands: "a", hold: &Account{Week: 100}, after: func(_ *Machine, a *Account) { a.NoUsage = true }},
			{words: "the usage page says nothing of resets, for an hour now", commands: "wait; wait; wait; wait; a", hold: &Account{Week: 100}, after: func(_ *Machine, a *Account) { a.Silent = "nothing" }},
			{words: "the usage page calls the resets unavailable, for an hour now", commands: "wait; wait; wait; wait; a", hold: &Account{Week: 100}, after: func(_ *Machine, a *Account) { a.Silent = "unavailable" }},
			{words: "the account is kept for pinned sessions", commands: "a", hold: &Account{Week: 100}, env: "SUBROUTER_PIN_ONLY_ACCOUNTS=a11"},
			{words: "one reset is good for two, the answer gets lost, and he sends it again", commands: "a; a", uses: "1", hold: &Account{Week: 100, NextClaims: []ClaimAnswer{{Lost: true}}, Resets: []*Reset{{ID: "for_two", Count: 2, Ends: in(3)}}}},
			{words: "one reset is good for two, and he uses it twice", commands: "a; a --yes", uses: "2", hold: &Account{Week: 100, Resets: []*Reset{{ID: "for_two", Count: 2, Ends: in(3)}}}},
			{words: "one of the two ran out yesterday, and is still on the list", commands: "a; a --yes", uses: "0 1", hold: &Account{Week: 100, Resets: []*Reset{reset("ran_out", -5), reset("lasts", 60)}}},
			{words: "the same for Codex", commands: "a; a --yes", uses: "0 1", hold: &Account{Codex: true, Week: 100, Resets: []*Reset{reset("ran_out", -5), reset("lasts", 60)}}},
			{words: "nobody says when the resets end", commands: "a", hold: &Account{Week: 100, Resets: []*Reset{endless("reset_0"), endless("reset_1")}}},
			{words: "the same for Codex", commands: "a", hold: &Account{Codex: true, Week: 100, Resets: []*Reset{endless("reset_0"), endless("reset_1")}}},
			{words: "he uses both, and means to", commands: "a; a --yes", uses: "1 1", hold: &Account{Week: 100}},
			{words: "Codex, and the week is used up", commands: "a", hold: &Account{Week: 100, Codex: true}},
			{words: "Codex, and half the week is left", commands: "a; a --yes", hold: &Account{Week: 50, Codex: true}},
			{words: "Codex, and he names the account by its address, as sr codex list shows it", commands: "a@example.com", hold: &Account{Week: 100, Codex: true}},
		})
	}},
	{"he-uses-the-resets-of-all-codex-accounts", virtual, func(s *Stage) {
		// The daemon keeps each account under a hash. Before he uses up a reset he reads whose it is, and which accounts nobody
		// could read. When nobody can read any, that is no list without accounts.
		s.World.byHand = true
		m := s.lab.machine("m", "SUBROUTER_AUTO_RESET=")
		m.up()
		all := []*Account{{Name: "a", WeekRolls: hours(100)}, {Name: "b", WeekRolls: hours(60)}, {Name: "c", WeekRolls: hours(80)}}
		for _, a := range all {
			a.Codex, a.Week, a.Resets = true, 100, []*Reset{reset("reset_0", 200), reset("reset_1", 300)}
		}
		m.hold(all...)
		s.set("c", func(a *Account) { a.NoUsage = true })
		_ = s.types(m, "reset", "--candidates")
		_ = s.types(m, "reset", "--all")
		_ = s.types(m, "reset", "--all", "--yes")
		for _, a := range all {
			s.set(a.Name, func(a *Account) { a.Week, a.NoUsage = 100, true })
		}
		for _, flags := range [][]string{{"--candidates"}, {"--all", "--yes"}} {
			if s.types(m, append([]string{"reset"}, flags...)...) == nil {
				s.judge.broke(shownAsTold, "sr reset %s ends well, and nobody could read an account", flags)
			}
		}
		for n, a := range all {
			if want := []string{"1 0", "1 0", "0 0"}[n]; a.used() != want {
				s.judge.broke(resetOnceNeverLapses, "%s: used %s, and not %s", a.Name, a.used(), want)
			}
		}
	}},
	{"he-uses-a-reset-while-only-the-answers-tell-his-limits", virtual, func(s *Stage) {
		// Nobody may read the usage page any more, and a chat goes on. Its answers say that more of Fable is used than the page did.
		s.World.byHand = true
		m := s.lab.machine("m", "SUBROUTER_AUTO_RESET=")
		m.up()
		a := &Account{Name: "a", Week: 60, Fable: 40, WeekRolls: hours(100), Resets: []*Reset{reset("week_reset", 60)}}
		m.hold(a)
		s.set("a", func(a *Account) { a.NoUsage, a.Fable = true, 90 })
		m.chat("s", fable).turn()
		time.Sleep(40 * time.Second)
		m.page() // a look gets the figures that the one before it asked for
		time.Sleep(20 * time.Second)
		said, err := m.tries("claude", "reset", "a", "--yes")
		if s.say("$ sr claude reset a --yes\n    %s\nused %s", strings.ReplaceAll(said, "\n", "\n    "), a.used()); a.used() != "1" {
			s.judge.broke(resetOnceNeverLapses, "he asked for a reset by the figures that the program showed him, and got none: %s, %v", said, err)
		}
	}},
	{"another-reset-comes-first-after-a-claim-that-failed", virtual, func(s *Stage) {
		// He asks for a reset, and Anthropic fails and uses nothing. Then it names the account's other reset first.
		s.World.byHand = true
		for n, c := range []struct{ words, daemon string }{{"he asks again", ""}, {"its last hour comes", "1"}} {
			m := s.lab.machine(fmt.Sprintf("m%d", n), "SUBROUTER_AUTO_RESET="+c.daemon)
			m.up()
			a := &Account{Name: fmt.Sprintf("a%d", n), Week: 60, WeekRolls: hours(100), Resets: []*Reset{reset("lasts", 60), reset("ends", 4)}, NextClaims: []ClaimAnswer{{Status: 500}}}
			m.hold(a)
			lasts, ends := a.Resets[0], a.Resets[1]
			s.quietly(func() {
				_, _ = m.tries("claude", "reset", a.Name, "--yes")
				time.Sleep(15 * time.Minute)
				s.set(a.Name, func(a *Account) { slices.Reverse(a.Resets) })
				if c.daemon == "" {
					_, _ = m.tries("claude", "reset", a.Name, "--yes")
					return
				}
				s.watch(m)
				time.Sleep(4 * time.Hour)
			})
			m.leaves()
			if s.say("%s: the reset that comes first now is used %d times, and the one that he asked for %d times", c.words, len(ends.Claimed), len(lasts.Claimed)); len(ends.Claimed) != 1 || len(lasts.Claimed) != 0 {
				s.judge.broke(resetOnceNeverLapses, "%s: the reset that comes first now is used %d times, and the one that he asked for %d times", c.words, len(ends.Claimed), len(lasts.Claimed))
			}
		}
	}},
	{"a-reset-on-an-account-whose-owner-keeps-a-share", virtual, func(s *Stage) {
		// The owner of an account keeps a quarter of it, and 3% are left above that. Twelve chats begin at nearly the same time. The
		// reset can't be reached from that share, so it brings no more of them there.
		s.fault = func(string, int) Answer { return Answer{Slow: 15 * time.Second} }
		var there [2]atomic.Int32
		for n, held := range [][]*Reset{nil, {reset("week_reset", 40)}} {
			s.quietly(func() {
				m := s.lab.machine(fmt.Sprintf("m%d", n), fmt.Sprintf("SUBROUTER_RESERVED_ACCOUNTS=kept%d=0.25", n))
				m.up()
				kept := &Account{Name: fmt.Sprintf("kept%d", n), Week: 72, WeekRolls: hours(100), Keeps: 25, Resets: held}
				m.hold(kept, &Account{Name: fmt.Sprintf("spare%d", n), Week: 20, WeekRolls: hours(140)})
				var all sync.WaitGroup
				for i := range 12 {
					c := m.chat(fmt.Sprintf("m%d-s%d", n, i), opus)
					all.Go(func() {
						if c.turn(); c.was == kept.Name {
							there[n].Add(1)
						}
					})
					time.Sleep(time.Second)
				}
				all.Wait()
				m.leaves()
			})
		}
		without, with := there[0].Load(), there[1].Load()
		if s.say("with the reset more of them begin there: %v", with > without+2); with > without+2 {
			s.judge.broke(burstFits, "%d of twelve chats begin on an account whose owner keeps a share, and %d without its reset", with, without)
		}
	}},
	{"a-fork-sends-fable-while-its-account-awaits-its-reset", virtual, func(s *Stage) {
		// A reading says that the week of the chat's account is spent, and its reset comes next. Most of its Fable was left.
		for n, boxed := range []bool{false, true} {
			mac := s.lab.machine(fmt.Sprintf("mac%d", n))
			mac.up()
			at := mac
			if boxed {
				at = s.lab.machine(fmt.Sprintf("box%d", n)).box()
				at.up()
				mac.hold(&Account{Name: fmt.Sprintf("z%d", n), Week: 95, Fable: 100, WeekRolls: hours(160)})
				mac.knows(at)
			}
			x := &Account{Name: fmt.Sprintf("x%d", n), Week: 50, Fable: 40, WeekRolls: hours(100), Resets: []*Reset{reset(fmt.Sprintf("week_reset_%d", n), 40)}}
			at.hold(x, &Account{Name: fmt.Sprintf("y%d", n), Week: 30, Fable: 30, WeekRolls: hours(120)})
			as := ""
			s.quietly(func() {
				c := mac.chat(fmt.Sprintf("s%d", n), fable)
				if c.turn(); c.was != x.Name {
					mac.stuck("the chat begins on %s", c.was)
				}
				time.Sleep(3 * time.Minute)
				s.set(x.Name, func(a *Account) { a.Week = 100 })
				at.settle()
				mac.settle()
				mac.chat(fmt.Sprintf("s%d", n), fable, "X-Claude-Code-Agent-Id", "agent-1", "X-Claude-Code-Agent-Type", "fork").turn()
				s.mu.Lock()
				for _, call := range s.calls {
					if call.Kind == "begun" && call.Turn != "" {
						as = call.Model
					}
				}
				s.mu.Unlock()
			})
			if s.say("on a box: %v. The fork is answered by %s, and the reset is used %s times", boxed, as, x.used()); as != fable {
				s.judge.broke(fableLast, "a fork is answered by %s while %s awaits a reset that gives Fable back", as, x.Name)
			}
			mac.leaves()
			if boxed {
				at.leaves()
			}
		}
	}},
	{"an-account-meets-its-limit-just-after-an-update", virtual, func(s *Stage) {
		// Five chats work on an account that refills in 20 hours and holds a reset for ten hours longer. Before the refill they spend
		// more of the week behind it than after, so it is used at the limit, and they stay.
		for n, change := range []string{"nothing", "a handover", "a restart"} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			x := &Account{Name: fmt.Sprintf("x%d", n), Week: 50, WeekRolls: hours(20), Resets: []*Reset{reset(fmt.Sprintf("week_reset_%d", n), 30)}}
			m.hold(x, &Account{Name: fmt.Sprintf("y%d", n), Week: 40, WeekRolls: hours(28)}, &Account{Name: fmt.Sprintf("z%d", n), Week: 20, WeekRolls: hours(110)})
			s.watch(m)
			s.mu.Lock()
			s.burn, s.five = 0.02, 5
			s.fault = func(string, int) Answer { return Answer{Drips: time.Minute} } // five minutes
			s.mu.Unlock()
			left := 0
			s.quietly(func() {
				var all sync.WaitGroup
				var over atomic.Bool
				var chats []*Chat
				for i := range 5 {
					c := m.chat(fmt.Sprintf("m%d-s%d", n, i), opus)
					chats = append(chats, c)
					all.Go(func() {
						for !over.Load() {
							c.turn()
							time.Sleep(10 * time.Second)
						}
					})
					time.Sleep(20 * time.Second)
				}
				time.Sleep(40 * time.Minute)
				switch change {
				case "a handover":
					m.deploy()
				case "a restart":
					m.restart()
				}
				time.Sleep(time.Minute)
				s.set(x.Name, func(a *Account) { a.Week = 100 })
				time.Sleep(20 * time.Minute)
				over.Store(true)
				all.Wait()
				for _, c := range chats {
					if c.was != x.Name {
						left++
					}
				}
			})
			m.leaves()
			if s.say("%s a minute before the limit: the reset is used %s times, and %d of five chats have left", change, x.used(), left); x.used() != "1" || left > 0 {
				s.judge.broke(warmChatStays, "%s a minute before the limit of %s: its reset is used %s times, and %d of five chats have left", change, x.Name, x.used(), left)
			}
		}
	}},
	{"a-chat-from-elsewhere-meets-the-limit-of-an-account-with-a-reset", virtual, func(s *Stage) {
		// The account lives on a box, and its chat comes from a laptop, from a rented machine or through a tunnel.
		for n, from := range []string{"the box itself", "a laptop", "a rented machine", "a tunnel"} {
			box := s.lab.machine(fmt.Sprintf("box%d", n)).box()
			box.up()
			a, b := one(100, reset("week_reset", 60)), &Account{Name: fmt.Sprintf("b%d", n), Week: 60, WeekRolls: hours(150)}
			a.Name = fmt.Sprintf("a%d", n)
			box.hold(a, b)
			door := box
			switch n {
			case 1:
				door = s.lab.machine(fmt.Sprintf("laptop%d", n))
				door.up()
				door.knows(box)
			case 2:
				door = s.lab.rented(fmt.Sprintf("rented%d", n), box)
			case 3:
				door = s.lab.tunnelled(fmt.Sprintf("tunnel%d", n), box)
				time.Sleep(time.Minute)
			}
			s.watch(box)
			s.say("a chat from %s", from)
			c := door.chat(fmt.Sprintf("s%d", n), opus)
			c.turn()
			s.set(a.Name, func(a *Account) { a.Week = 100 })
			for range 3 {
				c.turn()
				time.Sleep(time.Minute)
			}
			if c.was != a.Name && len(a.Resets[0].Claimed) > 0 {
				s.judge.broke(warmChatStays, "a chat from %s went from %s to %s in the moment in which the reset of %s was used for it", from, a.Name, c.was, a.Name)
			}
		}
	}},
	{"two-boxes-and-one-need", long, func(s *Stage) {
		// Each daemon claims for its own accounts, and the need is that of all of them together.
		for n, c := range []struct {
			words    string
			burn     float64 // of a turn
			lasts    float64 // hours
			one, two []*Account
		}{
			{"each box has an empty account with a reset, and the one with room runs out", 0.4, 6,
				only(&Account{Name: "holds1", Week: 100, WeekRolls: hours(120), Resets: []*Reset{reset("week_reset", 500)}}, &Account{Name: "works1", Week: 85, WeekRolls: hours(100)}),
				only(&Account{Name: "holds2", Week: 100, WeekRolls: hours(130), Resets: []*Reset{reset("week_reset", 500)}})},
			{"the first box has an account that nobody works on and that has its whole week, and the second an empty one with a reset", 0.4, 6,
				only(&Account{Name: "whole1", Week: 0, WeekRolls: hours(160)}, &Account{Name: "works1", Week: 85, WeekRolls: hours(100)}),
				only(&Account{Name: "holds2", Week: 100, WeekRolls: hours(130), Resets: []*Reset{reset("week_reset", 500)}})},
			{"the account of the first box runs out, those of the second have most of their weeks, and little is used", 0.04, 2.5, // a longer window counts at first only the accounts of the box that started first
				only(&Account{Name: "holds1", Week: 97, WeekRolls: hours(120), Resets: []*Reset{reset("week_reset", 3000)}}), plenty(11)},
			{"the accounts of the second box run out too", 0.4, 8,
				only(&Account{Name: "holds1", Week: 90, WeekRolls: hours(120), Resets: []*Reset{reset("week_reset", 3000)}}), only(&Account{Name: "works2", Week: 80, WeekRolls: hours(130)}, &Account{Name: "holds2", Week: 80, WeekRolls: hours(140), Resets: []*Reset{reset("week_reset", 3000)}})},
			{"the first box has two empty accounts with resets, and the usage page shows a claim after eight minutes. The one with room runs out", 0.4, 6,
				only(&Account{Name: "holds1", Week: 100, Behind: 8 * time.Minute, WeekRolls: hours(120), Resets: []*Reset{reset("week_reset", 500)}}, &Account{Name: "holds2", Week: 100, Behind: 8 * time.Minute, WeekRolls: hours(130), Resets: []*Reset{reset("week_reset", 500)}}),
				only(&Account{Name: "works2", Week: 85, WeekRolls: hours(100)})},
			{"the same, and nobody can read the page after a claim", 0.4, 6,
				only(&Account{Name: "holds1", Week: 100, ShyAfterClaim: true, WeekRolls: hours(120), Resets: []*Reset{reset("week_reset", 500)}}, &Account{Name: "holds2", Week: 100, ShyAfterClaim: true, WeekRolls: hours(130), Resets: []*Reset{reset("week_reset", 500)}}),
				only(&Account{Name: "works2", Week: 85, WeekRolls: hours(100)})},
		} {
			for _, a := range slices.Concat(c.one, c.two) {
				a.Name += "-" + fmt.Sprint(n)
				late := time.Since(s.lab.began)
				a.WeekRolls = a.WeekRolls.Add(late)
				for _, r := range a.Resets {
					r.Ends = r.Ends.Add(late)
				}
			}
			one, two := s.lab.machine(fmt.Sprintf("one%d", n)).box(), s.lab.machine(fmt.Sprintf("two%d", n)).box()
			one.up()
			two.up()
			one.hold(c.one...)
			two.hold(c.two...)
			one.knows(two)
			two.knows(one)
			s.mu.Lock()
			s.burn, s.five = c.burn, 5
			s.mu.Unlock()
			began := time.Now()
			s.quietly(func() {
				var busy sync.WaitGroup
				for i := range 4 {
					chat := one.chat(fmt.Sprintf("n%d-s%d", n, i), opus)
					busy.Go(func() {
						for time.Sleep(time.Duration(i) * 30 * time.Second); time.Since(began).Hours() < c.lasts; time.Sleep(5 * time.Minute) {
							chat.until(time.Minute, 3)
						}
					})
				}
				busy.Wait()
			})
			one.leaves()
			two.leaves()
			s.say("%s", c.words)
			for _, a := range slices.Concat(c.one, c.two) {
				for _, r := range a.Resets {
					said := "is not used"
					if len(r.Claimed) > 0 {
						said = "is used after " + about(r.Claimed[0].Sub(began))
					}
					s.say("  the reset of %s %s, and %d%% of its week are used in the end", a.Name, said, int(a.Week/10)*10)
				}
			}
		}
	}},
	{"a-chat-is-only-tried-on-an-account-with-a-reset", virtual, func(s *Stage) {
		// The account of a chat runs out. For a new chat the choice first takes the other account here, which has 1% left, and
		// then a box wins the turn. Somebody uses up that 1% elsewhere. Nobody works on the account, and the box has one with its
		// whole week.
		mac, box := s.lab.machine("mac"), s.lab.machine("box").box()
		mac.up()
		box.up()
		mac.hold(&Account{Name: "m1", Week: 60, WeekRolls: hours(100)}, &Account{Name: "m2", Week: 99, WeekRolls: hours(150), Resets: []*Reset{reset("week_reset", 500)}})
		box.hold(&Account{Name: "b1", Week: 58, WeekRolls: hours(53)}, &Account{Name: "b2", Week: 100, WeekRolls: time.Now().Add(5 * time.Minute)})
		mac.knows(box)
		s.watch(mac)
		s.mu.Lock()
		s.burn, s.five = 1.2, 5
		s.mu.Unlock()
		c := mac.chat("s1", opus)
		c.pin = "m1"
		s.quietly(func() {
			for range 30 {
				c.turn()
				c.pin = "" // it lives there now
				time.Sleep(2 * time.Minute)
			}
		})
		s.set("m1", func(a *Account) { a.Week = 100 })
		c.turn()
		mac.chat("s2", opus).turn()
		time.Sleep(3 * time.Minute)
		s.set("m2", func(a *Account) { a.Week = 100 })
		time.Sleep(10 * time.Minute)
		s.say("the reset of m2 is used %s times", s.account("m2").used())
	}},
	{"a-refusal-that-passes-uses-up-no-reset", virtual, func(s *Stage) {
		// The account of a chat is refused. The laptop's other one is spent and holds a reset, and nobody works on it.
		pauses, sheds := func(a *Account) { a.Pauses = time.Now().Add(45 * time.Second) }, func(a *Account) { a.Next = slices.Repeat([]Answer{{Status: 429, Shed: true}}, 4) }
		spent := func(a *Account) { a.Week = 100 }
		n := 0
		for _, model := range []string{opus, fable, gpt} {
			for _, c := range []struct {
				words string
				does  func(*Account)
				box   float64 // percent used of the week of the one account there, 0 without a box
				uses  string
			}{
				{"it is told to wait for 45 seconds, and a box has room", pauses, 10, "0"},
				{"it is refused four times in a row, and a box has room", sheds, 10, "0"},
				{"it is told to wait for 45 seconds, and there is no other", pauses, 0, "0"},
				{"its week is used up, and a box has nothing left", spent, 100, "1"},
				{"its week is used up, and there is no other", spent, 0, "1"},
			} {
				codex, in := model == gpt, func(h time.Duration) time.Time { return time.Now().Add(h * time.Hour) }
				p := &Account{Name: fmt.Sprintf("p%d", n), Codex: codex, Week: 40, WeekRolls: in(26)}
				q := &Account{Name: fmt.Sprintf("q%d", n), Codex: codex, Week: 100, WeekRolls: in(120), Resets: []*Reset{reset(fmt.Sprintf("week_reset_%d", n), 60)}}
				code, took := 0, time.Duration(0)
				s.quietly(func() {
					mac := s.lab.machine(fmt.Sprintf("mac%d", n))
					mac.up()
					mac.hold(p, q)
					defer mac.leaves()
					chats := []*Chat{mac.chat(fmt.Sprintf("s%d", n), model)}
					if c.box > 0 {
						box := s.lab.machine(fmt.Sprintf("box%d", n)).box()
						box.up()
						box.hold(&Account{Name: fmt.Sprintf("b%d", n), Codex: codex, Week: c.box, WeekRolls: in(130)})
						mac.knows(box)
						defer box.leaves()
					} else {
						chats = append(chats, mac.chat(fmt.Sprintf("t%d", n), model)) // which finds the account pausing already
					}
					for _, chat := range chats {
						if chat.turn(); chat.was != p.Name {
							mac.stuck("a chat begins on %s", chat.was)
						}
					}
					time.Sleep(3 * time.Minute)
					s.set(p.Name, c.does)
					began := time.Now()
					for _, chat := range chats {
						code = max(code, chat.until(15*time.Second, 20).Code)
					}
					took = time.Since(began)
				})
				n++
				s.say("%s, %s: the reset of the other account is used %s times", model, c.words, q.used())
				if q.used() != c.uses {
					s.judge.broke(resetOnceNeverLapses, "%s, %s: the reset of an account on which nobody works is used %s times, and not %s", model, c.words, q.used(), c.uses)
				}
				if code != 200 || took > 3*time.Minute {
					s.judge.broke(servedWhileAnyoneCan, "%s, %s: %d after %v", model, c.words, code, took.Round(time.Second))
				}
			}
		}
	}},
	{"a-turn-that-a-box-puts-off-uses-up-no-reset", virtual, func(s *Stage) {
		// A chat of a laptop lives on a box, which puts one turn off. The laptop's own account is spent since the chat began, and
		// holds a reset.
		for n, codex := range []bool{false, true} {
			mac, box, kind, model := s.lab.machine(fmt.Sprintf("mac%d", n)), s.lab.machine(fmt.Sprintf("box%d", n)).box(), "Claude", opus
			mac.up()
			box.up()
			if codex {
				kind, model = "Codex", gpt
			}
			m := &Account{Name: fmt.Sprintf("m%d", n), Codex: codex, Week: 50, WeekRolls: time.Now().Add(120 * time.Hour), Resets: []*Reset{reset(fmt.Sprintf("week_reset_%d", n), 60)}}
			b, d := &Account{Name: fmt.Sprintf("b%d", n), Codex: codex, Week: 40, WeekRolls: time.Now().Add(26 * time.Hour)}, &Account{Name: fmt.Sprintf("d%d", n), Codex: codex, Week: 30, WeekRolls: time.Now().Add(100 * time.Hour)}
			mac.hold(m)
			box.hold(b, d)
			mac.knows(box)
			var a Answered
			lives := ""
			s.quietly(func() {
				c := mac.chat(fmt.Sprintf("s%d", n), model)
				c.turn()
				time.Sleep(3 * time.Minute)
				c.turn()
				lives = c.was
				s.set(m.Name, func(a *Account) { a.Week = 100 })
				mac.settle()
				mac.page()
				time.Sleep(3 * time.Minute)
				s.set(lives, func(a *Account) { a.Pauses = time.Now().Add(45 * time.Second) })
				a = c.until(15*time.Second, 8)
			})
			s.say("%s: a chat on %s, and one turn is put off there. The reset of the laptop's own account is used %s times", kind, lives, m.used())
			if m.used() != "0" {
				s.judge.broke(resetOnceNeverLapses, "%s: one turn that %s put off for 45 seconds used up the reset of %s", kind, lives, m.Name)
			}
			if a.Code != 200 {
				s.judge.broke(servedWhileAnyoneCan, "%s: %d, and %s has room", kind, a.Code, d.Name)
			}
		}
	}},
	{"he-uses-a-reset-of-a-box-from-his-laptop", virtual, func(s *Stage) {
		s.World.byHand = true
		mac, box := s.lab.machine("mac", "SUBROUTER_AUTO_RESET="), s.lab.machine("box", "SUBROUTER_AUTO_RESET=", "SUBROUTER_PUBLIC_ADMIN=1").box().joins()
		mac.up()
		box.up()
		mac.hold(&Account{Name: "m1", Week: 100, WeekRolls: hours(90), Resets: []*Reset{reset("reset_m1", 60)}})
		box.hold(&Account{Name: "b1", Week: 100, WeekRolls: hours(90), Resets: []*Reset{reset("reset_b1", 60)}}, &Account{Name: "b2", Codex: true, Week: 100, WeekRolls: hours(90), Resets: []*Reset{reset("reset_b2", 60)}})
		mac.knows(box)
		says := func(args ...string) {
			said, err := mac.tries(args...)
			if err != nil {
				said = strings.TrimSpace(said + "\n" + err.Error())
			}
			s.say("$ sr %s\n    %s", strings.Join(args, " "), strings.ReplaceAll(said, "\n", "\n    "))
			time.Sleep(time.Minute)
		}
		s.say("his laptop knows the box as a peer alone")
		says("claude", "reset", "b1")
		mac.servedBy(true, false, box)
		s.say("now also as a server that he may command")
		says("claude", "reset", "b1")
		says("codex", "reset", box.inside(s.account("b2")))
		says("claude", "reset", "m1")
		says("claude", "reset", "nobody")
		for _, a := range s.accounts {
			s.say("%s: used %s", a.Name, a.used())
		}
	}},
}

// A hand is what somebody does himself about the two saved resets of account a.
type hand struct {
	words, commands string // a minute apart, but for "wait", which takes a quarter of an hour, and "restart"
	uses            string // how often each reset is used, "1 0" if nothing else is said
	hold            *Account
	after           func(*Machine, *Account)
	env             string
}

func (s *Stage) byHand(all []hand) {
	s.World.byHand = true
	for n, h := range all {
		m, a := s.lab.machine(fmt.Sprintf("m%d", n), "SUBROUTER_AUTO_RESET=", h.env), h.hold
		m.up()
		if a.Name = fmt.Sprintf("a%d", n); a.WeekRolls.IsZero() {
			a.WeekRolls = hours(100)
		}
		if a.Resets == nil {
			a.Resets = []*Reset{reset("reset_0", 60), reset("reset_1", 80)}
		}
		m.hold(a)
		if h.after != nil {
			s.set(a.Name, func(a *Account) { h.after(m, a) })
		}
		s.say("%s", h.words)
		for command := range strings.SplitSeq(h.commands, "; ") {
			switch command {
			case "wait":
				time.Sleep(15 * time.Minute)
				continue
			case "restart":
				m.restart()
				m.settle()
				continue
			}
			who, flags, _ := strings.Cut(command, " ")
			if who += fmt.Sprint(n); strings.Contains(who, "@") {
				who = a.Name + "@example.com"
			} else if a.Codex {
				who = m.inside(a)
			}
			args := append([]string{map[bool]string{false: "claude", true: "codex"}[a.Codex], "reset", who}, strings.Fields(flags)...)
			_ = s.types(m, args...)
		}
		m.leaves()
		if h.uses == "" {
			h.uses = "1 0"
		}
		if got := a.used(); got != h.uses {
			s.judge.broke(resetOnceNeverLapses, "%s: used %s, and not %s", h.words, got, h.uses)
		}
	}
}

// types is a command of sr that he gives, what it says, and a minute. The error is how it ends.
func (s *Stage) types(m *Machine, args ...string) error {
	said, err := m.tries(args...)
	if err != nil {
		said = strings.TrimSpace(said + "\n" + err.Error())
	}
	s.say("$ sr %s\n    %s", strings.Join(args, " "), strings.ReplaceAll(said, "\n", "\n    "))
	time.Sleep(time.Minute)
	return err
}

// claimed does something a minute after the first request for a reset of the machine's first account.
func (m *Machine) claimed(then func()) {
	a := m.accounts()[0]
	for {
		m.lab.mu.Lock()
		asked := len(a.claims) > 0
		m.lab.mu.Unlock()
		if time.Sleep(time.Minute); asked {
			then()
			return
		}
	}
}

func (m *Machine) accounts() (all []*Account) {
	for _, a := range m.lab.World.accounts {
		if a.machine == m.id {
			all = append(all, a)
		}
	}
	return all
}

// leaves is a machine whose part in a story is over. It is no outage to anybody, and nobody can use its accounts.
func (m *Machine) leaves() {
	m.gone = time.Now()
	must(m.down())
	for _, a := range m.accounts() {
		m.lab.set(a.Name, func(a *Account) { a.Own = true })
	}
}

// squandered is why a reset should not have been used now, by the owner's rules in docs/design/rulings.tsv and the books of
// its provider, or "".
func (w *World) squandered(a *Account, r *Reset, now time.Time) string {
	const nearlySpent, last = 99.5, time.Hour + time.Minute
	meter, name := a.Week, "week"
	if r.Fable {
		meter, name = a.Fable, "Fable"
	}
	rolls := a.WeekRolls
	if r.Fable {
		rolls = a.fableRolls()
	}
	toRoll, toEnd := rolls.Sub(now), r.Ends.Sub(now)
	switch {
	case a.PinnedOnly:
		return "and its owner keeps the account for himself"
	case toEnd <= last && a.Codex && toRoll.Hours()/a.period().Hours()-(1-a.Week/100) < 0.005:
		return fmt.Sprintf("and throws away more than it adds: %.1f%% of the week is used, and it rolls in %v", a.Week, toRoll.Round(time.Minute))
	case toEnd <= last && meter < 1:
		return fmt.Sprintf("and adds nothing: %.1f%% of its %s is used", meter, name)
	case toEnd <= last:
		return ""
	case meter < nearlySpent:
		return fmt.Sprintf("%v before it ends, with %.1f%% of its %s used", toEnd.Round(time.Minute), meter, name)
	case toRoll < day-time.Minute && w.moreAfter(a, r, rolls, now):
		return fmt.Sprintf("%v before the week comes back by itself, and it would have been good for %v after that", toRoll.Round(time.Minute), r.Ends.Sub(rolls).Round(time.Minute))
	case toRoll < day || now.Sub(a.turned) < 75*time.Minute:
		return ""
	}
	for _, b := range w.accounts { // nobody works on it: then one reset at a time
		known := 2 * time.Minute
		if b.machine != a.machine {
			known = 6 * time.Minute // a box reads another one's figures every five minutes for this: two that claim at once cost a reset each (PATCHES 157)
		}
		if b != a && w.uses(a.machine, b.machine) && b.Codex == a.Codex && !b.PinnedOnly && !b.Own && !b.Dead && !b.OnHold && b.Week < 1 && b.Five < 90 && !b.fresh.IsZero() && now.Sub(b.fresh) > known {
			return fmt.Sprintf("though nobody worked on the account and %s has had its whole week for %v", b.Name, now.Sub(b.fresh).Round(time.Minute))
		}
	}
	return ""
}

// moreAfter is whether a reset is still good when the next week ends too, or whether the chats, at their pace of the last two
// hours, would spend more than twice as much of its week after the free refill as before it.
func (w *World) moreAfter(a *Account, r *Reset, rolls, now time.Time) bool {
	pace := 0.0 // weeks an hour
	for _, c := range w.calls {
		if c.Kind == "begun" && c.Turn != "" && now.Sub(c.At) < 2*time.Hour && w.account(c.Account).Codex == a.Codex {
			pace += w.burn / 100 / 2
		}
	}
	good := r.Ends.Sub(rolls)
	return good >= week || min(1, pace*rolls.Sub(now).Hours()) < min(1, pace*good.Hours())/2
}

// saved is a reset that would have served this chat for half an hour by now, and that a daemon may use by the owner's rules,
// or "". An account whose last claim went wrong waits by another rule (PATCHES 93.2).
func (w *World) saved(c *Chat, now time.Time) string {
	w.mu.Lock()
	var one *Account
	for _, a := range w.accounts {
		if a.Codex != strings.HasPrefix(c.model, "gpt") || a.empty.IsZero() || now.Sub(a.empty) < 31*time.Minute || a.PinnedOnly || a.Own || a.Dead || a.OnHold || a.Keeps > 0 || a.Five >= 99 || now.Before(a.Cools.Add(30*time.Minute)) {
			continue
		}
		held, toRoll := a.held(now), a.WeekRolls.Sub(now)
		if a.Codex { // which starts a new week, and has to skip a quarter of one (PATCHES 94.2)
			toRoll -= 18 * time.Hour
			slices.SortFunc(held, func(r, s *Reset) int { return r.Ends.Compare(s.Ends) })
		}
		wentWrong := len(a.claims) > 0 && (a.claims[len(a.claims)-1].what != "carried out" || a.claims[len(a.claims)-1].at.After(now.Add(-30*time.Minute)))
		if len(held) > 0 && !held[0].Fable && !held[0].Paused && held[0].Clears == nil && held[0].Type == "" && toRoll > day+30*time.Minute && !wentWrong {
			one = a
		}
	}
	w.mu.Unlock()
	if one == nil || !c.from.reaches(one.machine, now, now) || c.from.lab.machines[one.machine-1].env["SUBROUTER_AUTO_RESET"] != "1" {
		return ""
	}
	return fmt.Sprintf("%s has been empty for %v with %s in hand", one.Name, now.Sub(one.empty).Round(time.Minute), one.held(now)[0].ID)
}

// used is how often each reset of an account was used.
func (a *Account) used() string {
	var uses []string
	for _, r := range a.Resets {
		uses = append(uses, fmt.Sprint(len(r.Claimed)))
	}
	return strings.Join(uses, " ")
}
