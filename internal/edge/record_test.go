//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Row is what the usage page says of one account.
type Row struct {
	ID, Label, Provider string
	Windows             []struct {
		Name               string
		UsedPercent        float64
		LimitWindowSeconds int64
		Feature            string
		At                 time.Time `json:"reset_at"`
	}
	Resets []struct {
		Count     int
		ExpiresAt string `json:"expires_at"`
		Expiry    string
	}
	Normalized *struct {
		NewSession struct {
			Eligible bool
			Reason   string
		} `json:"new_session"`
	}
}

func (m *Machine) page() (rows []Row) {
	_, body := m.call("GET", "/_subrouter/usage-status", nil)
	_ = json.Unmarshal(body, &rows)
	return rows
}

func (m *Machine) row(rows []Row, a *Account) *Row {
	i := slices.IndexFunc(rows, func(r Row) bool { return r.ID == a.Name || strings.HasPrefix(r.Label, a.Name+"@") })
	if i < 0 {
		return nil
	}
	return &rows[i]
}

// shownWithin is how late the page may be: a call gets the figures that the call before it asked for.
const shownWithin = 130 * time.Second

// shows holds what the page says of this machine's accounts against what their providers said last.
func (m *Machine) shows(rows []Row, now time.Time) {
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	for _, a := range m.lab.World.accounts {
		row, heard := m.row(rows, a), a.heard
		if a.machine != m.id || a.Own || a.Dead || row == nil || len(heard) == 0 {
			continue
		}
		within := shownWithin
		if a.NoUsage || a.Silent != "" || now.Sub(a.refused) < 6*time.Minute {
			within = 6 * time.Minute // while its usage page refuses or fails, the daemon goes by the answers to turns, and that takes it five minutes today
		}
		for len(heard) > 1 && now.Sub(heard[1].at) > within && !heard[1].at.Equal(heard[0].at) { // of two at once nobody knows the later
			heard = heard[1:]
		}
		last := heard[len(heard)-1]
		if before := m.since.Sub(last.at); before > 0 && before < time.Minute && now.Sub(m.since) < 10*time.Minute {
			continue // it heard that in its last minute, and need not have written it down
		}
		if len(row.Windows) == 0 && a.Meters != byUse && !a.Barred && !a.BarredTurns && now.Sub(last.at) < 5*time.Minute && now.Sub(last.at) > shownWithin && last.at.After(m.since) && now.Sub(a.lastClaim()) > 10*time.Minute {
			a.wrongly(m.lab.judge, 0, now, "%s at %s: the page shows no limit at all, and its provider named them %v before", a.Name, now.UTC().Format("Mon 15:04:05"), now.Sub(last.at).Round(time.Second))
		}
		for _, w := range row.Windows {
			name, which, told := "week", 0, func(t Told) (int, time.Time) { return t.week, t.weekRolls }
			switch {
			case w.Name == "reached" && slices.ContainsFunc(heard, func(t Told) bool { // so its provider said, on a page as old as any other
				return t.week >= 100 && w.At.Sub(t.weekRolls).Abs() < time.Minute || t.five >= 100 && w.At.Sub(t.fiveRolls).Abs() < time.Minute
			}):
				continue
			case w.Name == "oauth-apps-weekly" && w.UsedPercent == 100 || w.Name == "request-limit" || w.Name == "reached":
				a.out(m.lab.judge, w.At, now) // perhaps not a reading, but that a turn was refused
				continue
			case w.Name == "oauth-apps-weekly":
				name, which, told = "Fable", 1, func(t Told) (int, time.Time) { return t.fable, t.fableRolls }
			case w.Feature != "" || w.Name == "extra":
				continue
			case w.Name == "5h" || w.LimitWindowSeconds == int64(five.Seconds()):
				name, which, told = "five hours", 2, func(t Told) (int, time.Time) { return t.five, t.fiveRolls }
			case a.Meters == byUse || w.LimitWindowSeconds != int64(a.period().Seconds()):
				continue
			}
			used, rolls := told(last)
			spent := w.UsedPercent == 100 && []float64{a.Week, a.Fable, a.Five}[which] >= 100 // perhaps it heard so from a refusal
			if spent || !now.Before(rolls) || slices.ContainsFunc(heard, func(t Told) bool {
				used, rolls := told(t)
				off, shown := w.At.Sub(rolls), int(math.Round(w.UsedPercent))
				return (shown == used || shown < 100 && used < 100 && max(shown-used, used-shown) <= 2) && off.Abs() < 2*time.Second
			}) {
				continue // nobody has said anything of a window that is new
			}
			a.wrongly(m.lab.judge, which, now, "%s at %s: %.0f%% of its %s are used by the page, until %s. Its provider said %d%%, until %s, %v before", a.Name, now.UTC().Format("Mon 15:04:05"), w.UsedPercent, name, at(w.At), used, at(rolls), now.Sub(last.at).Round(time.Second))
		}
		m.showsResets(a, row, heard, now)
		m.takesChats(a, row, heard, now)
	}
}

// out judges an account that the page calls used up until some time: one of its limits is, and rolls then. When
// somebody pays more for a seat that is billed by use, nobody can say.
func (a *Account) out(j *Judge, until, now time.Time) {
	near := func(t time.Time) bool { return until.Sub(t).Abs() < time.Minute }
	if (a.Week >= 100 || a.Five >= 100 || a.Fable >= 100) && until.Sub(now) <= 10*time.Minute {
		return // it is, and the daemon does not know for how long
	}
	if now.Before(a.catchesUp) || a.Meters == byUse || a.WorkspaceFull || now.Sub(a.hasMoney) < 61*time.Minute || a.Meters == byMonth && a.Week >= 100 && until.Before(a.WeekRolls) || a.Week >= 100 && near(a.WeekRolls) || a.Five >= 100 && near(a.FiveRolls) || a.Fable >= 100 && near(a.fableRolls()) || until.Sub(now) < 2*time.Minute {
		return
	}
	a.wrongly(j, 3, now, "%s at %s: the page calls it used up until %s. By its provider's books %.0f%% of the week are used until %s, %.0f%% of the five hours until %s, %.0f%% of Fable", a.Name, now.UTC().Format("Mon 15:04:05"), at(until), a.Week, at(a.WeekRolls), a.Five, at(a.FiveRolls), a.Fable)
}

// wrongly breaks the promise when the page is wrong for the second minute in a row. For one minute it now and then shows an
// answer of an hour ago: usageReadReset falls back to it when the newer one was dropped (seen on 2026-12-23, for step 16).
func (a *Account) wrongly(j *Judge, what int, now time.Time, format string, args ...any) {
	if now.Sub(a.wrong[what]) < 90*time.Second {
		j.broke(shownAsTold, format, args...)
	}
	a.wrong[what] = now
}

// showsResets holds the resets on the page against those that the provider named. A page that names none says that it does not
// know, and it may not know for a while after a claim, a start, a refused reading or an outage.
func (m *Machine) showsResets(a *Account, row *Row, heard []Told, now time.Time) {
	const forgets = 12 * time.Minute
	last := heard[len(heard)-1]
	since := func(t time.Time) bool { return now.Sub(t) < forgets }
	unsure := len(a.claims) > 0 && since(a.claims[len(a.claims)-1].at) || since(m.since) || since(a.refused) || a.Silent != "" || since(a.speaks) || slices.ContainsFunc(m.lab.troubles, func(t Trouble) bool { return t.At.Before(now) && since(t.Ends) })
	if last.resets == nil || unsure && row.Resets == nil {
		return
	}
	var shown []string
	undated := 0
	for _, r := range row.Resets {
		for range r.Count {
			if ends, err := time.Parse(time.RFC3339Nano, r.ExpiresAt); err != nil {
				undated++ // OpenAI's page has only their number, and another one their ends
			} else {
				shown = append(shown, at(ends))
			}
		}
	}
	slices.Sort(shown)
	what := fmt.Sprintf("the resets %v and %d without an end", shown, undated)
	if used := a.stillShown(shown, now); used != "" {
		a.wrongly(m.lab.judge, 4, now, "%s at %s: the page says %s, and the one that ends at %s is used", a.Name, now.UTC().Format("Mon 15:04:05"), what, used)
		return
	}
	for _, t := range heard {
		if undated > 0 && len(shown)+undated == len(t.resets) {
			return
		}
		left := slices.Clone(shown)
		if missing := slices.DeleteFunc(slices.Clone(t.resets), func(ends string) bool {
			if i := slices.Index(left, ends); i >= 0 {
				left = slices.Delete(left, i, i+1)
				return true
			}
			e, _ := time.Parse(time.RFC3339, ends)
			return !now.Before(e) || slices.ContainsFunc(a.Resets, func(r *Reset) bool { // used, which its provider's page may show later
				return at(r.Ends) == ends && len(r.Claimed) > 0 && (now.Before(a.catchesUp) || !r.Claimed[len(r.Claimed)-1].Before(t.resetsAt))
			})
		}); len(missing)+len(left) == 0 {
			return
		}
	}
	if row.Resets == nil {
		what = "that it does not know the resets"
	}
	a.wrongly(m.lab.judge, 4, now, "%s at %s: the page says %s, and its provider named %v %v before", a.Name, now.UTC().Format("Mon 15:04:05"), what, last.resets, now.Sub(last.resetsAt).Round(time.Second))
}

// stillShown is the end of a reset that the page shows though it is used, and though the daemon heard so.
func (a *Account) stillShown(shown []string, now time.Time) string {
	if now.Before(a.catchesUp) {
		return ""
	}
	for _, r := range a.Resets {
		if r.left() > 0 || now.Sub(r.Claimed[len(r.Claimed)-1]) < shownWithin {
			continue
		}
		left, count := 0, 0
		for _, other := range a.Resets {
			if other.Ends.Equal(r.Ends) {
				left += other.left()
			}
		}
		for _, ends := range shown {
			if ends == at(r.Ends) {
				count++
			}
		}
		if count > left {
			return at(r.Ends)
		}
	}
	return ""
}

// old has an account's usage page go on for a while with what it shows now, whatever happens meanwhile.
func (a *Account) old(d time.Duration) {
	before := *a
	before.before = nil
	a.before, a.catchesUp = &before, time.Now().Add(d)
}

// A lesson is what a provider's refusal teaches a daemon that has a second account. New chats come every five minutes for an
// hour and a half, and the first account is the one they would go to.
type lesson struct {
	words  string
	first  Account        // but for its name, its week and its rolls, when these are not given
	hits   func(*Account) // what happens at its provider before the second turn of a chat that lives on it
	after  map[int]string // by minutes: "restart", "update", "refill", "sign in"
	models []string       // of the new chats, the first one's if nothing is said
	alone  bool           // nobody looks at the usage page
	single bool           // the second account is used up for days, so a turn is refused until the first one is back
	box    bool           // both accounts live on a box, and the chats come from a laptop
	socket bool           // Codex, by its WebSocket
}

func (s *Stage) lessons(all []lesson) {
	for n, l := range all {
		m := s.lab.machine(fmt.Sprintf("m%d", n))
		door := m
		if l.box {
			door = s.lab.machine(fmt.Sprintf("laptop%d", n))
			door.up()
			m.box()
		}
		m.up()
		a := &l.first
		if a.Name = fmt.Sprintf("a%d", n); a.Week == 0 {
			a.Week = 30
		}
		rolls := func(at time.Time, hours float64) time.Time {
			if at.IsZero() {
				return time.Now().Add(time.Duration(hours * float64(time.Hour)))
			}
			return at.Add(time.Since(s.lab.began))
		}
		a.WeekRolls, a.FiveRolls = rolls(a.WeekRolls, 26), rolls(a.FiveRolls, 3)
		if !a.FableRolls.IsZero() {
			a.FableRolls = rolls(a.FableRolls, 0)
		}
		b := &Account{Name: fmt.Sprintf("b%d", n), Codex: a.Codex, Week: 97, WeekRolls: rolls(time.Time{}, 140)} // it takes chats when it must
		if l.single {
			b.Week = 100
		}
		m.hold(a, b)
		if l.box {
			door.knows(m)
		}
		if !l.alone {
			s.watch(m)
		}
		if door != m {
			s.watch(door)
		}
		if l.models == nil {
			l.models = []string{map[bool]string{false: opus, true: gpt}[a.Codex]}
		}
		by := make([]strings.Builder, len(l.models))
		refused := 0
		s.quietly(func() {
			c := door.chat(fmt.Sprintf("m%d-first", n), l.models[0])
			turn := c.turn
			if l.socket {
				turn = c.SocketTurn
			}
			turn()
			s.set(a.Name, l.hits)
			turn()
			asked := func() (count int) {
				s.mu.Lock()
				defer s.mu.Unlock()
				for _, call := range s.calls {
					if call.Turn != "" && call.Account == a.Name && call.Kind != "begun" {
						count++
					}
				}
				return count
			}
			before := asked()
			for minute := 5; minute <= 90; minute += 5 {
				time.Sleep(5 * time.Minute)
				switch l.after[minute] {
				case "restart":
					m.restart()
				case "update":
					m.deploy()
				case "update the laptop":
					door.deploy()
				case "refill":
					s.set(a.Name, func(a *Account) { a.Week, a.Five, a.Fable, a.before = 0, 0, 0, nil })
				case "let in":
					s.set(a.Name, func(a *Account) { a.Barred, a.BarredTurns = false, false })
				case "pin":
					c := door.chat(fmt.Sprintf("p%d", n), opus)
					c.pin = a.Name
					c.turn()
				case "sign in":
					s.set(a.Name, func(a *Account) { a.signIn(time.Now()) })
					m.call("POST", "/_subrouter/account-import", a.imported())
				}
				for i, model := range l.models {
					went := door.chat(fmt.Sprintf("m%d-%d-%d", n, i, minute), model).turn().By
					if went == "" {
						went = "-"
					}
					by[i].WriteString(went[:1])
				}
			}
			refused = asked() - before
		})
		m.leaves()
		if door != m {
			door.leaves()
		}
		said := []string{}
		for i := range by {
			said = append(said, fmt.Sprintf("%s to %s", l.models[i], by[i].String()))
		}
		s.say("%s: new chats go %s, and the first refuses %d more", l.words, strings.Join(said, ", "), refused)
	}
}

var record = []Scenario{
	{"what-a-refusal-teaches", long, func(s *Stage) {
		in := func(minutes float64) time.Time { return time.Now().Add(time.Duration(minutes * float64(time.Minute))) }
		week := func(a *Account) { a.Week = 100 }
		hours := func(a *Account) { a.Five = 100 }
		unread := func(a *Account) { a.Week, a.NoUsage = 100, true }
		stale := func(a *Account) { a.old(time.Hour); a.Week = 100 }
		s.lessons([]lesson{
			{words: "the week is used up, and rolls after 47 minutes", first: Account{WeekRolls: in(47)}, hits: week, single: true},
			{words: "the five hours are used up, and roll after 47 minutes", first: Account{FiveRolls: in(47)}, hits: hours},
			{words: "Fable is used up, and the week is not", hits: func(a *Account) { a.Fable = 100 }, models: []string{fable, opus}},
			{words: "the week is used up, and nobody may read the usage page", first: Account{WeekRolls: in(47)}, single: true, hits: unread},
			{words: "the same, and nobody looks", first: Account{WeekRolls: in(47)}, single: true, hits: unread, alone: true},
			{words: "the same, and the daemon is restarted after ten minutes", first: Account{WeekRolls: in(47)}, single: true, hits: unread, after: map[int]string{10: "restart"}},
			{words: "the same, and the daemon is updated after ten minutes", first: Account{WeekRolls: in(47)}, single: true, hits: unread, after: map[int]string{10: "update"}},
			{words: "the same, and the daemon renews the login every twelve minutes", first: Account{WeekRolls: in(47), LoginFor: 12 * time.Minute}, single: true, hits: unread},
			{words: "the week is used up, and the usage page fails", first: Account{WeekRolls: in(47)}, single: true, hits: func(a *Account) { a.Week, a.Silent = 100, "an error" }},
			{words: "it refuses nothing, and there is a web page where the usage page was", first: Account{Week: 60}, hits: func(a *Account) { a.Silent = "a web page" }},
			{words: "the week is used up, and the usage page shows the old figures for an hour", hits: stale},
			{words: "the same, and the daemon is updated after ten minutes", hits: stale, after: map[int]string{10: "update"}},
			{words: "the week is used up, and Anthropic gives it back early after half an hour", hits: week, after: map[int]string{30: "refill"}},
			{words: "it refuses one turn without naming a limit", hits: func(a *Account) { a.Next = []Answer{{Shed: true}} }},
			{words: "it refuses six turns without naming a limit", hits: func(a *Account) { a.Next = slices.Repeat([]Answer{{Shed: true}}, 6) }},
			{words: "it refuses one turn and says to wait for eight minutes", hits: func(a *Account) { a.Next = []Answer{{Shed: true, Wait: 8 * time.Minute}} }},
			{words: "it refuses a login, and somebody signs in again after half an hour", hits: func(a *Account) { a.Dead = true }, after: map[int]string{30: "sign in"}},
			{words: "it refuses nothing, and its usage page leaves out the week's figure", first: Account{Week: 60}, hits: func(a *Account) { a.Silent = "the week" }},
			{words: "Codex: it refuses nothing, and its usage page leaves out the week's figure", first: Account{Codex: true, Week: 60}, hits: func(a *Account) { a.Silent = "the week" }},
			{words: "Codex: it refuses nothing, and nobody may read the usage page", first: Account{Codex: true, Week: 60}, hits: func(a *Account) { a.NoUsage = true }},
			{words: "Codex: the week is used up, and rolls after 47 minutes", first: Account{Codex: true, WeekRolls: in(47)}, hits: week},
			{words: "Codex: the five hours are used up, and roll after 47 minutes", first: Account{Codex: true, FiveRolls: in(47)}, hits: hours},
			{words: "Codex on its socket: the week is used up, and rolls after 47 minutes", socket: true, first: Account{Codex: true, WeekRolls: in(47)}, hits: week},
			{words: "Codex on its socket: the five hours are used up, and roll after 47 minutes", socket: true, first: Account{Codex: true, FiveRolls: in(47)}, hits: hours},
			{words: "Codex: the week is used up, and nobody may read the usage page", first: Account{Codex: true, WeekRolls: in(47)}, single: true, hits: unread},
			{words: "Codex: the same, and the daemon is updated after ten minutes", first: Account{Codex: true, WeekRolls: in(47)}, single: true, hits: unread, after: map[int]string{10: "update"}},
			{words: "Codex: the same, and the daemon renews the login every twelve minutes", first: Account{Codex: true, WeekRolls: in(47), LoginFor: 12 * time.Minute}, single: true, hits: unread},
			{words: "Codex: the week is used up, and the usage page fails", first: Account{Codex: true, WeekRolls: in(47)}, single: true, hits: func(a *Account) { a.Week, a.Silent = 100, "an error" }},
			{words: "Codex: it refuses nothing, and there is a web page where the usage page was", first: Account{Codex: true, Week: 60}, hits: func(a *Account) { a.Silent = "a web page" }},
			{words: "Codex: the week is used up, and the usage page shows the old figures for an hour", first: Account{Codex: true}, hits: stale},
			{words: "Codex: the week is used up, and OpenAI gives it back early after half an hour", first: Account{Codex: true}, hits: week, after: map[int]string{30: "refill"}},
			{words: "Codex: it refuses one turn without naming a limit", first: Account{Codex: true}, hits: func(a *Account) { a.Next = []Answer{{Shed: true}} }},
			{words: "Codex: it refuses one turn and says to wait for eight minutes", first: Account{Codex: true}, hits: func(a *Account) { a.Next = []Answer{{Shed: true, Wait: 8 * time.Minute}} }},
			{words: "Codex: the week is used up, and OpenAI counts it where the five hours were", first: Account{Codex: true, Meters: weekFirst, WeekRolls: in(47)}, single: true, hits: week},
			{words: "Codex: its plan has not the model", first: Account{Codex: true}, hits: func(a *Account) { a.Lacks = gpt }},
			{words: "Codex: the same, and the daemon is updated after ten minutes", first: Account{Codex: true}, hits: func(a *Account) { a.Lacks = gpt }, after: map[int]string{10: "update"}},
			{words: "Codex: the model with a limit of its own is used up", first: Account{Codex: true, Spark: 60}, hits: func(a *Account) { a.Spark = 100 }, models: []string{spark, gpt}},
		})
	}},
	{"what-a-refusal-on-a-box-teaches", long, func(s *Stage) {
		in := func(minutes float64) time.Time { return time.Now().Add(time.Duration(minutes * float64(time.Minute))) }
		week := func(a *Account) { a.Week = 100 }
		unread := func(a *Account) { a.Week, a.NoUsage = 100, true }
		s.lessons([]lesson{
			{words: "the week is used up, and rolls after 47 minutes", box: true, first: Account{WeekRolls: in(47)}, hits: week, single: true},
			{words: "the five hours are used up, and roll after 47 minutes", box: true, first: Account{FiveRolls: in(47)}, hits: func(a *Account) { a.Five = 100 }},
			{words: "Fable is used up, and the week is not", box: true, hits: func(a *Account) { a.Fable = 100 }, models: []string{fable, opus}},
			{words: "the week is used up, and nobody may read the usage page", box: true, first: Account{WeekRolls: in(47)}, hits: unread, single: true},
			{words: "the same, and the box is updated after ten minutes", box: true, first: Account{WeekRolls: in(47)}, hits: unread, single: true, after: map[int]string{10: "update"}},
			{words: "the same, and the laptop is updated after ten minutes", box: true, first: Account{WeekRolls: in(47)}, hits: unread, single: true, after: map[int]string{10: "update the laptop"}},
			{words: "the week is used up, and Anthropic gives it back early after half an hour", box: true, hits: week, after: map[int]string{30: "refill"}},
			{words: "it refuses a login, and somebody signs in again after half an hour", box: true, hits: func(a *Account) { a.Dead = true }, after: map[int]string{30: "sign in"}},
			{words: "Codex: the week is used up, and rolls after 47 minutes", box: true, first: Account{Codex: true, WeekRolls: in(47)}, hits: week, single: true},
			{words: "Codex: the week is used up, and OpenAI gives it back early after half an hour", box: true, first: Account{Codex: true}, hits: week, after: map[int]string{30: "refill"}},
		})
	}},
	{"chats-that-come-together", virtual, func(s *Stage) {
		// A chat counts on its account from the moment when it is placed, before anybody has answered it, and for as long as its
		// turn runs. All come within half a second and are answered after nine seconds.
		for n, c := range []struct {
			words string
			weeks []float64
			boxed bool
			count int
		}{
			{"twenty chats, four accounts with much room", []float64{30, 30, 30, 30}, false, 20},
			{"sixty chats, four accounts with much room", []float64{30, 30, 30, 30}, false, 60},
			{"twenty chats, and the account that is lost first has 3% of its week left", []float64{97, 30, 30, 30}, false, 20},
			{"twenty chats, and the two accounts that are lost first are small ones", []float64{30, 30, 30, 30}, false, 20},
			{"twenty chats from a laptop, four accounts on a box", []float64{30, 30, 30, 30}, true, 20},
			{"twenty chats from a laptop, and the account on the box that is lost first has 3% of its week left", []float64{97, 30, 30, 30}, true, 20},
		} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			door := m
			if c.boxed {
				door = s.lab.machine(fmt.Sprintf("laptop%d", n))
				door.up()
				m.box()
			}
			m.up()
			var all []*Account
			for i, used := range c.weeks {
				all = append(all, &Account{Name: fmt.Sprintf("a%d-%d", i+1, n), Week: used, WeekRolls: time.Now().Add(time.Duration(60+20*i) * time.Hour)})
			}
			if strings.Contains(c.words, "small ones") {
				all[0].Plan, all[1].Plan = "max", "pro" // a quarter and a twentieth of the others
			}
			m.hold(all...)
			if c.boxed {
				door.knows(m)
			}
			time.Sleep(time.Minute)
			s.mu.Lock()
			s.fault = func(string, int) Answer { return Answer{Slow: 9 * time.Second} }
			from := len(s.calls)
			s.mu.Unlock()
			s.quietly(func() {
				var busy sync.WaitGroup
				for i := range c.count {
					chat := door.chat(fmt.Sprintf("m%d-s%d", n, i), opus)
					busy.Go(func() { time.Sleep(time.Duration(i) * 10 * time.Millisecond); chat.turn() })
				}
				busy.Wait()
			})
			var count [4]int
			s.mu.Lock()
			for _, call := range s.calls[from:] {
				if i := slices.IndexFunc(all, func(a *Account) bool { return a.Name == call.Account }); i >= 0 && call.Kind == "begun" {
					count[i]++
				}
			}
			s.fault = nil
			s.mu.Unlock()
			s.say("%s: they go %d %d %d %d", c.words, count[0], count[1], count[2], count[3])
			if most, least := slices.Max(count[:]), slices.Min(count[1:]); most > takes && least < takes {
				s.judge.broke(burstFits, "%s: one account got %d of them and another %d", c.words, most, least)
			}
			m.leaves()
			if door != m {
				door.leaves()
			}
		}
	}},
	// That a warm chat moves with its main model while the daemon runs on is asked here alone: internal/proxy asks it after a restart, and of a chat that a box has.
	{"a-chat-changes-its-main-model", virtual, func(s *Stage) {
		m := s.lab.machine("mac")
		m.up()
		m.hold(&Account{Name: "a1", Week: 30, Fable: 100, WeekRolls: hours(20)}, &Account{Name: "a2", Week: 60, Fable: 20, WeekRolls: hours(140)})
		c := m.chat("s1", opus)
		for _, model := range []string{opus, haiku, opus, fable, haiku, fable, opus, opus} {
			if model != haiku && model != c.model {
				c.model, c.was = model, "" // it may go where that model has room
				s.say("its main model is %s now", model)
			}
			if model == haiku {
				c.small()
			} else {
				c.turn()
			}
			time.Sleep(5 * time.Minute)
		}
	}},
	{"a-chat-comes-back-to-a-model-while-the-line-to-its-box-is-dead", virtual, func(s *Stage) {
		// Its cache for that model lives there, so it waits for the box, though the other model was answered here meanwhile.
		for n, dead := range []time.Duration{4 * time.Second, 40 * time.Second} {
			mac, box := s.lab.machine(fmt.Sprint("mac", n)), s.lab.machine(fmt.Sprint("box", n)).box()
			mac.up()
			box.up()
			mac.hold(disliked(fmt.Sprint("m", n)))
			box.hold(liked(fmt.Sprint("b", n)))
			mac.knows(box)
			name := fmt.Sprint("s", n)
			chat, other := mac.chat(name, opus), mac.chat(name, sonnet)
			chat.turn()
			s.set(fmt.Sprint("m", n), func(a *Account) { a.Week, a.WeekRolls = 20, hours(8) })
			time.Sleep(10 * time.Minute)
			other.turn()
			s.say("the line to the box is dead for %s, and the chat comes back to Opus", dead)
			s.lab.off(box, dead)
			chat.until(10*time.Second, 8)
			time.Sleep(2 * time.Minute)
			chat.turn()
		}
	}},
	// That a chat of one machine finds each of its models where it was is asked here alone: internal/proxy asks it of a chat that a box has.
	{"a-chat-asks-another-model-in-between", long, func(s *Stage) {
		// Claude Code sends one turn of an Opus chat to Sonnet now and then. On 2026-12-24 a chat came back from that to another
		// account 95 times in a day, and was written anew there. Each model has a Chat of its own here, so the judge holds both.
		for n, where := range []string{"both accounts are the laptop's", "both are a box's", "the second is a box's", "the first is a box's", "each is another box's, and the chat a rented machine's"} {
			first, second := liked(fmt.Sprintf("a%d", n)), disliked(fmt.Sprintf("b%d", n))
			var door *Machine
			var all []*Machine
			if n == 4 {
				one, two := s.lab.boxes([]*Account{first}, []*Account{second})
				door, all = s.lab.rented("rented", one, two), []*Machine{one, two}
			} else {
				mac, box := s.lab.machine(fmt.Sprintf("mac%d", n)), s.lab.machine(fmt.Sprintf("box%d", n)).box()
				door, all = mac, []*Machine{mac, box}
				holds := map[*Machine][]*Account{}
				for i, a := range []*Account{first, second} {
					at := mac
					if n == 1 || n == 2 && i == 1 || n == 3 && i == 0 {
						at = box
					}
					holds[at] = append(holds[at], a)
				}
				for _, m := range all {
					m.up()
					m.hold(holds[m]...)
				}
				mac.knows(box)
			}
			s.say("%s", where)
			name := fmt.Sprintf("s%d", n)
			chat, other := door.chat(name, opus), door.chat(name, sonnet)
			fork := door.chat(name, opus, "X-Claude-Code-Agent-Id", "agent-1", "X-Claude-Code-Agent-Type", "fork")
			s.quietly(func() {
				for range 7 { // the daemons have run for over an hour then
					chat.turn()
					time.Sleep(10 * time.Minute)
				}
			})
			chat.turn()
			fork.turn()
			s.set(first.Name, func(a *Account) { a.Week, a.WeekRolls = 80, hours(150) })
			s.set(second.Name, func(a *Account) { a.Week, a.WeekRolls = 30, hours(20) })
			time.Sleep(12 * time.Minute)
			s.say("a new chat would go to %s now. The other model thinks for 20 seconds, and the chat does not wait for it", second.Name)
			s.set(second.Name, func(a *Account) { a.Next = append(a.Next, Answer{Slow: 20 * time.Second}) })
			var asked sync.WaitGroup
			asked.Go(func() { other.turn() })
			time.Sleep(10 * time.Second)
			fork.turn()
			chat.turn()
			asked.Wait()
			time.Sleep(5 * time.Minute)
			chat.turn()
			fork.turn()
			other.turn()
			s.say("every daemon is restarted")
			for _, m := range all {
				m.restart()
			}
			time.Sleep(time.Minute)
			fork.turn()
			chat.turn()
			s.say("a model that it has not used frees it from its account")
			third := door.chat(name, fable)
			third.turn()
			s.quietly(func() {
				for range 7 {
					time.Sleep(9 * time.Minute)
					third.turn()
				}
			})
			s.say("and so does one that it has not used for an hour")
			chat.turn()
			other.turn()
			s.set(second.Name, func(a *Account) { a.Five, a.FiveRolls = 100, hours(4) })
			s.say("%s has used up its five hours when the chat comes back", second.Name)
			chat.turn()
		}
	}},
	{"another-login-under-the-same-name", virtual, func(s *Stage) {
		// What the daemon knew of the account before is nothing to the new one: neither its week, nor its reset, nor a refusal.
		m := s.lab.machine("mac")
		m.up()
		first, second := &Account{Name: "a1", Week: 100, WeekRolls: hours(120), Resets: []*Reset{reset("week_reset", 500)}}, &Account{Name: "x1", Week: 10, WeekRolls: hours(20)}
		other := disliked("a2")
		m.hold(first, other)
		m.chat("s1", opus).turn()
		s.mu.Lock()
		s.add(second)
		second.machine = m.id
		s.mu.Unlock()
		login := second.imported().(map[string]any)
		login["claude"].(map[string]any)["name"] = "a1"
		says := func(when string) {
			row := m.row(m.page(), first)
			week := "no figure"
			for _, w := range row.Windows {
				if w.Name == "7d" {
					week = fmt.Sprintf("%.0f%% used", w.UsedPercent)
				}
			}
			s.say("%s the page says of a1: %s of its week, %d resets", when, week, len(row.Resets))
		}
		says("before")
		s.mu.Lock()
		first.Own = true // it is not in the pool any more
		s.mu.Unlock()
		code, _ := m.call("POST", "/_subrouter/account-import", login)
		s.say("a login of somebody else is put under the name a1: %d", code)
		m.page()
		time.Sleep(10 * time.Second)
		says("ten seconds later")
		m.chat("s2", opus).turn()
		m.restart()
		m.page()
		says("after a restart")
		m.chat("s3", opus).turn()
	}},
	{"accounts-that-openai-counts-otherwise", virtual, func(s *Stage) {
		m := s.lab.machine("mac")
		m.up()
		m.hold(&Account{Name: "c1", Codex: true, Meters: weekFirst, Week: 20, WeekRolls: hours(30)}, &Account{Name: "c2", Codex: true, Week: 60, WeekRolls: hours(60)},
			&Account{Name: "c3", Codex: true, Meters: byUse, Week: 10, WeekRolls: hours(400)})
		s.watch(m)
		n := 0
		three := func(words string) {
			s.say("%s", words)
			for range 3 {
				n++
				m.chat(fmt.Sprintf("x%d", n), gpt).turn()
			}
			time.Sleep(3 * time.Minute)
		}
		three("c1 has a week and no five hours, c2 has both, and c3 costs money")
		s.set("c1", func(a *Account) { a.Week = 100 })
		three("the week of c1 is used up")
		s.set("c2", func(a *Account) { a.Five, a.FiveRolls = 100, time.Now().Add(3*time.Hour) })
		three("so are the five hours of c2")
		s.set("c3", func(a *Account) { a.Week = 100 })
		three("the money of c3 is spent")
		s.say("$ sr status\n    %s", strings.ReplaceAll(m.says("status"), "\n", "\n    "))
	}},
	{"a-refusal-names-every-account", virtual, func(s *Stage) {
		m := s.lab.machine("mac", "SUBROUTER_PIN_ONLY_ACCOUNTS=pinned", "SUBROUTER_RESERVED_ACCOUNTS=kept=0.3")
		m.up()
		m.hold(&Account{Name: "spent", Week: 100, WeekRolls: hours(50)}, &Account{Name: "hours", Week: 40, Five: 100, FiveRolls: hours(2), WeekRolls: hours(60)}, &Account{Name: "ended", Week: 40, WeekRolls: hours(70)},
			&Account{Name: "pinned", Week: 10, PinnedOnly: true}, &Account{Name: "kept", Week: 75, Keeps: 30, WeekRolls: hours(90)}, &Account{Name: "fable", Week: 100, Fable: 100, WeekRolls: hours(80)})
		s.set("ended", func(a *Account) { a.Dead = true })
		m.settle()
		m.chat("s1", opus).turn()
		time.Sleep(time.Minute)
		m.chat("s1", opus).turn()
		s.say("$ sr status\n    %s", strings.ReplaceAll(m.says("status"), "\n", "\n    "))
	}},
	{"a-provider-says-when-its-usage-page-answers-again", virtual, func(s *Stage) {
		// Whoever asks before that is only put off for longer.
		for n, c := range []struct {
			codex bool
			then  string
		}{{false, "nothing"}, {false, "a restart"}, {false, "an update"}, {true, "nothing"}, {true, "a restart"}} {
			m := s.lab.machine(fmt.Sprintf("m%d", n))
			m.up()
			a := &Account{Name: fmt.Sprintf("a%d", n), Codex: c.codex, Week: 30, WeekRolls: hours(100), SaysWhen: true}
			m.hold(a)
			s.watch(m)
			time.Sleep(3 * time.Minute)
			ends := time.Now().Add(40 * time.Minute)
			s.set(a.Name, func(a *Account) { a.Refused, a.Week = []span{{time.Now(), ends}}, 70 })
			time.Sleep(15 * time.Minute)
			switch c.then {
			case "a restart":
				m.restart()
			case "an update":
				m.deploy()
			}
			time.Sleep(time.Until(ends))
			read := len(a.reads)
			late := time.Duration(0)
			for ; len(a.reads) == read && late < time.Hour; late += 10 * time.Second {
				time.Sleep(10 * time.Second)
			}
			s.say("%s refuses for 40 minutes, and %s comes in between: asked %d times too early, and read %d seconds after the end", map[bool]string{false: "Anthropic", true: "OpenAI"}[c.codex], c.then, a.early, int(late.Seconds()))
			m.leaves()
		}
	}},
	{"a-week-that-waits-for-its-first-turn", virtual, func(s *Stage) {
		// The owner, 2026-11-22: the daemon starts the week of a Codex account by itself, with one tiny request.
		for n, c := range []struct {
			words string
			fails []Answer
			env   string
			works bool
		}{
			{"nobody works", nil, "", false},
			{"nobody works, and the first request fails", []Answer{{Status: 500}}, "", false},
			{"nobody works, and the daemon may not", nil, "SUBROUTER_SELF_START_WEEK=0", false},
			{"the daemon may not, and somebody begins three chats after an hour", nil, "SUBROUTER_SELF_START_WEEK=0", true},
		} {
			m := s.lab.machine(fmt.Sprintf("m%d", n), c.env)
			m.up()
			a := &Account{Name: fmt.Sprintf("a%d", n), Codex: true, Week: 40, Waits: true, WeekRolls: time.Now().Add(30 * time.Minute)}
			m.hold(a, &Account{Name: fmt.Sprintf("b%d", n), Codex: true, Week: 60, WeekRolls: hours(100)})
			s.watch(m)
			time.Sleep(20 * time.Minute)
			rolled := a.WeekRolls
			s.set(a.Name, func(a *Account) { a.Next = c.fails })
			began, asked := "not within two hours", 0
			by := ""
			s.quietly(func() {
				for time.Since(rolled) < 2*time.Hour {
					time.Sleep(time.Minute)
					if s.mu.Lock(); began == "not within two hours" && time.Now().After(rolled.Add(time.Minute)) && !a.waiting {
						began = fmt.Sprintf("%s after the roll", about(time.Since(rolled)))
					}
					s.mu.Unlock()
					if c.works && by == "" && time.Since(rolled) > time.Hour {
						for i := range 3 {
							by += m.chat(fmt.Sprintf("m%d-%d", n, i), gpt).turn().By[:1]
						}
					}
				}
			})
			s.mu.Lock()
			for _, call := range s.calls {
				if call.Account == a.Name && call.Turn == "" && call.Kind != "claim" {
					asked++
				}
			}
			s.mu.Unlock()
			s.say("%s: the week begins %s, the daemon has sent %d requests of its own, and the chats go to %q", c.words, began, asked, by)
			m.leaves()
		}
	}},
	{"what-the-daemon-wrote-down-is-torn", virtual, func(s *Stage) {
		// Each file in which a daemon keeps what it knows of accounts and chats is cut in half while it is down, one at a time.
		m := s.lab.machine("mac")
		m.up()
		m.hold(&Account{Name: "a1", Week: 60, WeekRolls: hours(100)}, &Account{Name: "a2", Week: 30, WeekRolls: hours(20), Resets: []*Reset{reset("week_reset", 500)}}, &Account{Name: "a3", Week: 100, WeekRolls: hours(90)})
		s.watch(m)
		c := m.chat("s1", opus)
		c.pin = "a1"
		c.turn()
		c.pin = "" // it lives there now, where no new chat goes
		s.quietly(func() {
			for range 6 {
				time.Sleep(20 * time.Minute)
				c.turn()
			}
		})
		answers := func(yes bool, d time.Duration) { // the usage page of the two others
			for _, name := range []string{"a2", "a3"} {
				s.set(name, func(a *Account) { a.NoUsage = !yes })
			}
			time.Sleep(d)
		}
		answers(false, 3*time.Minute)
		root := filepath.Join(m.home, ".subrouter")
		var files []string
		must(filepath.WalkDir(root, func(file string, d os.DirEntry, err error) error {
			name := strings.TrimPrefix(file, root+"/")
			if err == nil && d.Type().IsRegular() && (strings.HasSuffix(file, ".json") || strings.HasSuffix(file, ".jsonl")) && !strings.Contains(name, "claude") {
				files = append(files, name)
			}
			return nil
		}))
		slices.Sort(files)
		var whole []byte
		for n, name := range append([]string{"none"}, files...) {
			was := ""
			s.quietly(func() {
				m.stop()
				if n > 0 {
					if whole != nil { // the person corrects this one, as the daemon asks
						must(os.WriteFile(filepath.Join(root, "config.json"), whole, 0o600))
						whole = nil
					}
					text := must1(os.ReadFile(filepath.Join(root, name)))
					if name == "config.json" {
						whole = text
					}
					must(os.WriteFile(filepath.Join(root, name), text[:len(text)/2], 0o600))
					m.forgot = time.Now()
				}
				m.start()
				if name == "sessions.json" { // nobody knows where they lived
					for _, chat := range s.lab.chats {
						chat.was = ""
					}
				}
				fresh := m.chat(fmt.Sprintf("n%d", n), opus)
				was = c.turn().By + ", and a new one on " + fresh.turn().By
				time.Sleep(3 * time.Minute)
			})
			know := []string{}
			for _, r := range m.page() {
				for _, w := range r.Windows {
					if w.Name == "7d" {
						know = append(know, fmt.Sprintf("%s %.0f%%", r.ID, w.UsedPercent))
					}
				}
			}
			s.say("%s: the chat goes on on %s. The page knows %s", name, was, strings.Join(know, ", "))
			s.quietly(func() {
				answers(true, 15*time.Minute)
				answers(false, 3*time.Minute)
				c.pin = "a1"
				c.turn()
				c.pin = ""
			})
		}
	}},
	{"what-the-page-says", long, func(s *Stage) {
		m := s.lab.machine("mac")
		m.up()
		a1, a2 := &Account{Name: "a1", Week: 41, Five: 12, Fable: 23, WeekRolls: hours(30), FiveRolls: hours(1)}, &Account{Name: "a2", Week: 100, Five: 3, Fable: 55, WeekRolls: hours(100), Resets: []*Reset{reset("ran_out", -5), reset("week_reset", 60), {ID: "fable_reset", Fable: true, Ends: in(50)}}}
		c1, c2 := &Account{Name: "c1", Codex: true, Week: 64, Five: 31, WeekRolls: hours(70), Resets: []*Reset{reset("ran_out", -5), reset("credit", 80)}}, &Account{Name: "c2", Codex: true, Meters: weekFirst, Week: 8, WeekRolls: hours(90)}
		m.hold(a1, a2, c1, c2)
		s.watch(m)
		show := func(words string) {
			time.Sleep(3 * time.Minute)
			s.say("%s\n    %s", words, strings.ReplaceAll(m.says("status"), "\n", "\n    "))
		}
		show("in the beginning")
		s.set("a1", func(a *Account) { a.Week, a.Five, a.Fable = 52, 60, 30 })
		s.set("c1", func(a *Account) { a.Week, a.Five = 71, 80 })
		show("somebody uses a1 and c1 elsewhere")
		s.set("a1", func(a *Account) { a.Refused = []span{{time.Now(), time.Now().Add(20 * time.Minute)}}; a.Week = 55 })
		time.Sleep(3 * time.Minute)
		show("Anthropic refuses the readings of a1")
		m.chat("s1", opus).turn()
		show("a1 answers a turn, which says how much is used")
		m.deploy()
		show("the daemon is updated")
		m.restart()
		show("the daemon is restarted")
		time.Sleep(time.Until(a1.FiveRolls.Add(3 * time.Minute)))
		show("the five hours of a1 have rolled")
		s.mu.Lock()
		s.World.byHand = true
		s.mu.Unlock()
		m.says("claude", "reset", "a2", "--yes")
		show("the reset for the week of a2 is used")
		time.Sleep(time.Until(a1.WeekRolls.Add(3 * time.Minute)))
		show("the week of a1 has rolled")
	}},
}
