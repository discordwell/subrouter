//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

func init() { kinds = append(kinds, Kind{"crowds", (*Lab).crowds}) }

// Where new chats go when many come together, on accounts of every size, at any point of a window, while an owner keeps a share,
// while somebody has put an account first, and while a usage page is silent. The judge here knows how much a chat spends and how
// large a plan is, since a person knows that too. It speaks only where every sensible rule would say the same, and leaves a wide
// margin: what the program makes of a close call is its own affair.

// A wish is that somebody put an account first: until a time, and with empty also until its week is used up.
type wish struct {
	account      string
	since, until time.Time
	empty        bool
	over         time.Time // when it ended before its time
}

// A crowd is what the judge of a world of many chats knows besides the providers' books.
type crowd struct {
	w      *World
	wishes []wish
	wrong  []mistake
	spent  []reading
}

// A mistake is what a list says wrong of an account, and since when.
type mistake struct {
	what        string
	since, last time.Time
}

// reading is how much of its week an account has used, for what is spent in an hour.
type reading struct {
	account string
	at      time.Time
	week    float64
	rolls   time.Time
}

const (
	knownBy  = 3 * time.Minute // after which everybody knows what a provider or a person has said
	hardly   = 0.6             // of what a chat spends as a rule: less than any
	clearly  = 1.6             // more than any
	fiveHeld = 0.159           // of a week in five hours, the least that was measured for a provider
)

// size is a plan's week, in weeks of the provider's usual plan.
func (a *Account) size() float64 {
	switch {
	case a.Codex && a.Plan == "pro":
		return 15
	case !a.Codex && a.Plan == "max":
		return 0.25
	case !a.Codex && a.Plan == "pro":
		return 0.05
	}
	return 1
}

// spends is what a chat that works without a pause spends in an hour, in weeks of the usual plan. Measured for Claude in December
// 2026. For Codex nobody has measured it, and the program goes by twice as much.
func (a *Account) spends() float64 {
	if a.Codex {
		return 0.015
	}
	return 0.0075
}

// toldBy is what a provider said of an account in the minutes before a moment, and from then on. All of it has to say the same,
// before anybody can be blamed. It is empty when the last word was old then, or when the account's machine had just started.
func (w *World) toldBy(a *Account, at time.Time) []Told {
	heard := a.heard
	for len(heard) > 1 && at.Sub(heard[1].at) > knownBy {
		heard = heard[1:]
	}
	if len(heard) == 0 || !heard[0].at.Before(at.Add(-time.Minute)) || at.Sub(heard[0].at) > 10*time.Minute {
		return nil
	}
	return heard
}

// chatsNear is how many chats have had a turn on an account at about a time, without one of them: as many as may count there.
func (w *World) chatsNear(a *Account, at time.Time, but string) int {
	return len(w.chatsWith(but, func(s Call) (counts, more bool) {
		return s.Account == a.Name && !s.At.After(at.Add(30*time.Second)), at.Sub(s.At) < 12*time.Minute
	}))
}

// atWork is how many of them a provider was answering then: as many as must count.
func (w *World) atWork(a *Account, at time.Time, but string) int {
	return len(w.chatsWith(but, func(s Call) (counts, more bool) {
		return s.Account == a.Name && s.Kind == "begun" && !s.At.After(at) && s.At.Add(w.lasted[s.Turn]).After(at), at.Sub(s.At) < 12*time.Minute
	}))
}

// underWay is what turns that began at the same time may take of a small plan's week beyond a share that is kept, in percent.
func (w *World) underWay(a *Account) float64 {
	if !w.plans {
		return 0
	}
	return 8 * w.burn / a.size()
}

// rush is how many chats have come to the accounts of a machine just before.
func (w *World) rush(machine int32, at time.Time) int {
	return len(w.chatsWith("", func(s Call) (counts, more bool) {
		a := w.account(s.Account)
		return a != nil && a.machine == machine && !s.At.After(at.Add(time.Second)), at.Sub(s.At) < 3*time.Second
	}))
}

func (w *World) chatsWith(but string, is func(Call) (counts, more bool)) (names []string) {
	for i := len(w.calls) - 1; i >= 0; i-- {
		s := w.calls[i]
		counts, more := is(s)
		if !more {
			break
		}
		if name := strings.TrimRight(s.Turn, "0123456789"); counts && s.Turn != "" && name != "turn-"+but+"-" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// free is what others than its owner may spend of its week, in weeks of the usual plan. On the last day that is all of it, from
// about then on.
func (a *Account) free(t Told, at time.Time, about time.Duration) float64 {
	left := float64(100 - t.week)
	if t.weekRolls.Sub(at) > day+about {
		left -= a.Keeps
	}
	return a.size() * left / 100
}

// hasRoom is whether an account surely takes one more chat beside those on it, in words, or "". An account that nobody uses takes
// one while a fifth of its limits is left. Else what its chats spend within two hours, or until a limit refills, has to fit into
// what is left of that limit.
func (w *World) hasRoom(a *Account, model string, at time.Time, but string) string {
	told, on := w.toldBy(a, at), w.chatsNear(a, at, but)
	if len(told) == 0 || !a.can(model, time.Now()) || a.waiting || a.PinnedOnly || a.Meters != "" || at.Sub(w.started(a.machine)) < knownBy {
		return ""
	}
	each, size := clearly*a.spends()*float64(on+1), a.size()
	if a.Codex {
		each = 1.1 * a.spends() * float64(on+1) // here the program goes by a number, and not by what it measured
	}
	for _, t := range told {
		toRoll, toFive := t.weekRolls.Sub(at).Hours(), max(0, t.fiveRolls.Sub(at).Hours())
		hours, week, fable := fiveHeld*size*float64(100-t.five)/100, a.free(t, at, -time.Hour), size/2*float64(100-t.fable)/100
		if toFive == 0 {
			hours, toFive = fiveHeld*size, 5
			t.five = 0
		}
		// What was used of the five hours so far goes on as it did.
		if soFar := max(1, 5-toFive); toRoll < 0.5 || t.five > 92 || float64(t.five)/soFar*toFive > 0.7*float64(100-t.five) {
			return ""
		}
		if !strings.Contains(model, "fable") {
			fable = size
		}
		if on == 0 {
			if week < 0.1*size || t.five > 80 && toFive > 1 || fable < 0.1*size {
				return ""
			}
			continue
		}
		usual := takes * size
		if float64(on+1) > 0.75*usual || hours < each*min(2, toFive) || fable < each*2 || week < each*toRoll && week < 2*clearly*a.spends()*usual {
			return ""
		}
	}
	t := told[len(told)-1]
	return fmt.Sprintf("%s has %d chats and %d%% of its week left until %s, of which %.0f%% are kept, and %d%% of its five hours until %s", a.Name, on, 100-t.week, t.weekRolls.UTC().Format("Mon 15:04"), a.Keeps, 100-t.five, t.fiveRolls.UTC().Format("Mon 15:04"))
}

// overrun is whether an account surely has far more chats than it can pay for, in words, or "". One that somebody has put first
// takes four times as many as a rule. comes is the chat that has just got there.
func (w *World) overrun(a *Account, at time.Time, comes string, wished bool) string {
	told, on := w.toldBy(a, at), float64(w.atWork(a, at, comes))
	if comes != "" {
		on++
	}
	if len(told) == 0 || on < 3 || a.Meters != "" {
		return ""
	}
	each, size, share := hardly*a.spends(), a.size(), 0.22
	why := ""
	for _, t := range told {
		toRoll, toFive := t.weekRolls.Sub(at).Hours(), t.fiveRolls.Sub(at).Hours()
		if toRoll < 0.5 || toFive < 0.1 {
			return ""
		}
		hours, week, spent := share*size*float64(100-t.five)/100, max(0, a.free(t, at, time.Hour)), each*min(2, toRoll)
		usual := takes * size
		if wished {
			usual *= 4
		}
		switch {
		case on > 2*hours/(each*min(2, toFive))+2:
			why = fmt.Sprintf("%.0f chats work on %s, and %d%% of its five hours are left until %s", on, a.Name, 100-t.five, t.fiveRolls.UTC().Format("Mon 15:04"))
		case on > 2*week/spent+2:
			why = fmt.Sprintf("%.0f chats work on %s, and %d%% of its week are left until %s, of which %.0f%% are kept", on, a.Name, 100-t.week, t.weekRolls.UTC().Format("Mon 15:04"), a.Keeps)
		case toRoll > 25 && on > 1.5*max(usual, week/(each*toRoll))+2:
			why = fmt.Sprintf("%.0f chats work on %s, whose plan is %.2f of the usual one, and %d%% of its week are left until %s", on, a.Name, size, 100-t.week, t.weekRolls.UTC().Format("Mon 15:04"))
		default:
			return ""
		}
	}
	return why
}

// sooner is whether an account surely loses its week before another one, by when it rolls and by the last moment to begin with
// it: a whole week takes a day to spend, since five hours hold only a part of it.
func (w *World) sooner(a, got *Account, c *Chat, at time.Time) bool {
	mine, theirs := w.toldBy(a, at), w.toldBy(got, at)
	if len(mine) == 0 || len(theirs) == 0 {
		return false
	}
	// To an agent on this machine its own accounts count double. So a box's account has to be lost in half the time.
	half := func(hours float64) float64 {
		if c.from != nil && !c.from.relays && got.machine == c.from.id && a.machine != c.from.id && hours > 24 {
			return max(24, hours/2)
		}
		return hours
	}
	for _, x := range mine {
		for _, y := range theirs {
			begin := func(t Told, takes float64) float64 {
				return t.weekRolls.Sub(at).Hours() - takes*float64(100-t.week)/100
			}
			if y.weekRolls.Before(at) || x.weekRolls.Before(at) || x.weekRolls.Sub(at).Hours()+3 > half(y.weekRolls.Sub(at).Hours()) || begin(x, 20)+3 > half(begin(y, 34)) {
				return false
			}
		}
	}
	return true
}

// first is whether an account is put first at a time, and perhaps: shortly before or after it is.
func (c *crowd) first(account string, at time.Time) (surely, perhaps bool) {
	for _, f := range c.wishes {
		ends := f.until
		if !f.over.IsZero() {
			ends = f.over
		}
		if f.account == account && !at.Before(f.since) && at.Before(ends.Add(2*knownBy)) {
			perhaps = true
			surely = at.Sub(f.since) > knownBy && ends.Sub(at) > knownBy && (!f.empty || c.w.account(account).Week < 97)
		}
	}
	return surely, perhaps
}

// leftToFable is whether a chat of another model may have gone past an account because Fable runs short and that one has some
// left (the owner, 2026-12-25: "once that starts being a rate-limiting factor all the fable preservation code kicks in"): at the
// pace of the last hour or of the last six, more than a quarter of what all accounts have left would be used before they roll.
// The program begins at half. w.mu is held.
func (w *World) leftToFable(c *Chat, a *Account, at time.Time) bool {
	if a.Codex || a.Fable >= 100 || strings.Contains(c.model, "fable") {
		return false
	}
	hour, six, left, longest := 0.0, 0.0, 0.0, 0.0
	for _, call := range w.calls {
		if ago := at.Sub(call.At); call.Kind == "begun" && strings.Contains(call.Model, "fable") && ago < 6*time.Hour+knownBy {
			if six += w.burn / 100; ago < time.Hour+knownBy {
				hour += w.burn / 100
			}
		}
	}
	for _, x := range w.accounts {
		if !x.Codex {
			left, longest = left+x.size()*(100-x.Fable)/200, max(longest, x.WeekRolls.Sub(at).Hours())
		}
	}
	return max(hour, six/6)*longest > left/4
}

// placed judges where a chat went that had no place, or had to leave the one that it had.
func (c *crowd) placed(chat *Chat, got *Account, able []string, at time.Time) (promise, what string) {
	w := c.w
	if strings.Contains(chat.model, "haiku") || chat.model == spark || got.waiting || at.Sub(w.started(got.machine)) < knownBy {
		return "", ""
	}
	if chat.was == "" && w.turns[chat.name] > 1 {
		return "", "" // its first turn was broken off, and it has a place since that nobody but its daemon knows
	}
	_, wished := c.first(got.Name, at)
	for _, name := range able {
		a := w.account(name)
		if a == got || a.Codex != got.Codex || len(a.held(at)) > 0 {
			continue
		}
		room := w.hasRoom(a, chat.model, at, chat.name)
		if room == "" || a.machine != got.machine && w.rush(a.machine, at) > 1 {
			continue // whoever chooses may have asked that machine twice and come too late, and then it takes what it has itself
		}
		if over := w.overrun(got, at, chat.name, wished); over != "" {
			return burstFits, fmt.Sprintf("though %s. %s", over, room)
		}
		switch surely, perhaps := c.first(name, at); {
		case wished, len(got.held(at)) > 0: // a reset that ends sooner may bring it to the front
		case surely:
			return weekSpentToTheEnd, fmt.Sprintf("though somebody has put %s first%s. %s", name, refusing(chat, a, at), room)
		case !perhaps && w.sooner(a, got, chat, at) && !w.leftToFable(chat, a, at):
			t := got.lately(at)
			return weekSpentToTheEnd, fmt.Sprintf("whose week rolls at %s, and %s is lost sooner%s. %s", t[len(t)-1].weekRolls.UTC().Format("Mon 15:04"), name, refusing(chat, a, at), room)
		}
	}
	return "", ""
}

// pageRefused is whether the usage page of an account refuses at a time, or did until minutes ago.
func (a *Account) pageRefused(at time.Time) bool {
	return slices.ContainsFunc(a.Refused, func(s span) bool { return at.After(s.from) && at.Before(s.to.Add(2*knownBy)) })
}

// refusing says so when the usage page of another machine's account refuses.
func refusing(chat *Chat, a *Account, at time.Time) string {
	if (chat.from.relays || chat.from.id != a.machine) && a.pageRefused(at) {
		return ", and its usage page has refused since"
	}
	return ""
}

// listed is what sr pool, sr plot and sr claude first read of an account.
type listed struct {
	Pool, ID, Label, Provider, Why string
	Sessions, Most                 int
	Takes                          bool `json:"takes_chats"`
	Pace                           *struct {
		Spends float64 `json:"spends_per_hour"`
	}
	First *struct{ Until time.Time }
}

// reads holds the lists of some machines against the books and against each other, every other minute.
func (c *crowd) reads(machines []*Machine) {
	type line struct {
		of  *Account
		by  *Machine
		row listed
	}
	var all []line
	for _, m := range machines {
		var list struct{ Accounts []listed }
		if _, body := m.call("GET", "/_subrouter/budget.json", nil); json.Unmarshal(body, &list) != nil || time.Since(m.since) < knownBy {
			continue
		}
		for _, row := range list.Accounts {
			name := row.ID
			if label, _, is := strings.Cut(row.Label, "@"); is {
				name = label // Codex's accounts have another name inside
			}
			if a := by(c.w, name); a != nil {
				all = append(all, line{a, m, row})
			}
		}
	}
	now, w := time.Now(), c.w
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, l := range all {
		a, m, row, name := l.of, l.by, l.row, l.of.Name
		// A list is wrong when look after look says so. Where a look cannot tell, the next one may.
		says := func(what string, right, wrong bool, format string, args ...any) {
			what = m.name + " " + name + " " + what
			i := slices.IndexFunc(c.wrong, func(x mistake) bool { return x.what == what })
			if i >= 0 && (right || now.Sub(c.wrong[i].last) > 10*time.Minute) {
				i, c.wrong = -1, slices.Delete(c.wrong, i, i+1)
			}
			if right || !wrong {
				return
			}
			if i < 0 {
				i, c.wrong = len(c.wrong), append(c.wrong, mistake{what, now, now})
			}
			lasts := knownBy
			if a.machine != m.id { // what another machine heard is up to a minute old, and chats come and go
				lasts *= 3
			}
			x := &c.wrong[i]
			if x.last = now; now.Sub(x.since) > lasts {
				w.judge.broke(shownAsTold, "%s at %s: %s", name, now.UTC().Format("Mon 15:04:05"), fmt.Sprintf(format, args...))
				x.since = now.Add(time.Hour)
			}
		}
		if a.machine != m.id { // another machine goes by what the account's own says
			i := slices.IndexFunc(all, func(o line) bool { return o.of == a && o.by.id == a.machine })
			if i < 0 {
				continue
			}
			own, known := all[i].row, ""
			if a.Keeps > 0 && own.Takes == row.Takes {
				known = ", and its owner keeps a share of it"
			}
			differ := (own.First == nil) != (row.First == nil)
			says("first", !differ, differ, "somebody has put it first (%v) by its own machine's list, and (%v) by that of %s", own.First != nil, row.First != nil, m.name)
			differ = own.Takes != row.Takes || own.Takes && max(own.Most, row.Most) > min(own.Most, row.Most)+max(2, own.Most/5)
			says("takes", !differ, differ, "by its own machine's list it takes chats (%v), up to %d (%s), and by that of %s (%v), up to %d (%s)%s", own.Takes, own.Most, own.Why, m.name, row.Takes, row.Most, row.Why, known)
			continue
		}
		surely, perhaps := c.first(name, now)
		says("first", row.First != nil, surely && row.First == nil, "somebody has put it first, and the list does not say so any more")
		says("not first", row.First == nil, !perhaps && row.First != nil, "the list says that somebody has put it first, and that is over")
		near, at := w.chatsNear(a, now, ""), w.atWork(a, now.Add(-5*time.Second), "")
		off := row.Sessions > near+1 || row.Sessions < at/2 && now.Sub(m.since) > 40*time.Minute // after an update chats stay with the older one for a while
		says("chats", !off, off, "the list counts %d chats on it. %d had a turn there within ten minutes, and %d have one now", row.Sessions, near, at)
		room, over, told := w.hasRoom(a, opus, now, ""), w.overrun(a, now, "", perhaps), w.toldBy(a, now)
		if len(a.held(now)) > 0 {
			room = ""
		}
		says("takes none", row.Takes, !row.Takes && room != "", "the list says that it takes no new chats (%s). %s", row.Why, room)
		kept := a.Keeps > 0 && len(told) > 0 && !slices.ContainsFunc(told, func(t Told) bool { return a.free(t, now, time.Hour) >= 0 })
		if kept && over == "" {
			over = fmt.Sprintf("Its owner keeps %.0f%%, and %.0f%% of its week are left", a.Keeps, 100-a.Week)
		}
		says("takes more", !row.Takes, row.Takes && over != "", "the list says that it takes new chats (%s). %s", row.Why, over)
		if spent := c.paced(a, now); spent > 0 && row.Pace != nil && row.Pace.Spends > 0 && now.Sub(m.since) > 40*time.Minute { // it says 0 when its readings have a gap
			off := row.Pace.Spends > 2.5*spent || row.Pace.Spends < spent/2.5
			says("spends", !off, off, "the list says that it spends %.4f of a week an hour. By its provider's books it was %.4f, in the last six hours", row.Pace.Spends, spent)
		}
	}
}

// paced is what an account has spent in an hour, over the last six, in weeks of the usual plan. It is 0 when that is too little to
// tell, or when its owner has used it up himself.
func (c *crowd) paced(a *Account, now time.Time) float64 {
	c.spent = append(c.spent, reading{a.Name, now, a.Week, a.WeekRolls})
	c.spent = slices.DeleteFunc(c.spent, func(r reading) bool { return now.Sub(r.at) > 6*time.Hour+5*time.Minute })
	was := c.spent[slices.IndexFunc(c.spent, func(r reading) bool { return r.account == a.Name })]
	last := was.week
	for _, r := range c.spent {
		if r.account == a.Name {
			if r.week-last > 3 {
				return 0
			}
			last = r.week
		}
	}
	if now.Sub(was.at) < 6*time.Hour || !was.rolls.Equal(a.WeekRolls) || a.Week-was.week < 6 || len(c.w.toldBy(a, now)) == 0 {
		return 0
	}
	return (a.Week - was.week) / 100 * a.size() / now.Sub(was.at).Hours()
}

// puts is somebody who puts an account first, on the machine that has it.
func (c *crowd) puts(m *Machine, a *Account, until time.Duration, empty bool) {
	row := m.row(m.page(), a)
	if row == nil {
		return
	}
	provider := map[bool]string{false: "claude", true: "codex"}[a.Codex]
	ask := map[string]any{"provider": provider, "account": row.ID, "empty": empty, "by": "somebody"}
	now := time.Now()
	wished := wish{account: a.Name, since: now, until: now.Add(until), empty: empty}
	if empty {
		wished.until = now.Add(week)
	} else {
		ask["until"] = wished.until.UTC()
	}
	code, said := m.call("POST", "/_subrouter/first", ask)
	m.lab.tape.line("==== somebody puts %s first until %s, or until it is empty (%v): %d %.100s", a.Name, wished.until.UTC().Format("Mon 15:04"), empty, code, said)
	if code != 200 {
		c.w.judge.broke(weekSpentToTheEnd, "nobody can put %s first: %d %.200s", a.Name, code, said)
		return
	}
	c.w.mu.Lock()
	defer c.w.mu.Unlock()
	c.takesBack(a.Name, now)
	c.wishes = append(c.wishes, wished)
}

// takesBack ends the wish on an account. w.mu is held.
func (c *crowd) takesBack(account string, now time.Time) {
	for i := range c.wishes {
		if f := &c.wishes[i]; f.account == account && f.over.IsZero() && now.Before(f.until) {
			f.over = now
		}
	}
}

// started is when the program of a machine started last.
func (w *World) started(machine int32) time.Time {
	if w.startedAt == nil {
		return time.Time{}
	}
	return w.startedAt(machine)
}

// crowds is a day on which new chats come in bursts. Nothing fails but the usage pages, now and then.
func (l *Lab) crowds(draw *rand.Rand) {
	codex, c := draw.IntN(2) == 0, &crowd{w: l.World}
	l.judgesChoice = c.placed
	l.startedAt = func(machine int32) time.Time { return l.machines[machine-1].since }
	l.burn, l.plans = 0.02+0.03*draw.Float64(), true
	claims := []string{"1", "1", "1", "1", "0", "", ""}[draw.IntN(7)] // nobody uses a saved reset by himself, where that is not said
	minutes := func(from, to int) time.Duration { return time.Duration(from*60+draw.IntN((to-from)*60)) * time.Second }

	some := func(name string) (all []*Account, keeps string) {
		for i := range 2 + draw.IntN(3) {
			a := &Account{Name: fmt.Sprintf("%s%d", name, i+1), Week: 85 * draw.Float64(), WeekRolls: l.began.Add(minutes(5*60, 165*60)), Five: 40 * draw.Float64(), FiveRolls: l.began.Add(minutes(10, 300))}
			if draw.IntN(3) == 0 {
				a.WeekRolls = l.began.Add(minutes(6*60, 36*60)) // on its last day nothing is kept any more
			}
			if a.Codex = codex && draw.IntN(2) == 0; a.Codex {
				a.Plan = []string{"plus", "plus", "pro"}[draw.IntN(3)]
			} else {
				a.Plan, a.Fable = []string{"", "", "", "max", "max", "pro"}[draw.IntN(6)], a.Week*draw.Float64()
				if draw.IntN(4) == 0 {
					a.Fable = 88 + 12*draw.Float64()
				}
			}
			shares := []float64{0, 0, 0, 0, 5, 10, 20, 30, 50}
			if a.size() < 1 {
				shares = shares[3:]
			}
			if a.Keeps = shares[draw.IntN(len(shares))]; a.Keeps > 0 {
				id, share := a.Name, fmt.Sprintf("=%.2f", a.Keeps/100)
				if a.Codex {
					id += "@example.com"
				}
				if a.Keeps == 5 {
					share = "" // as it is when nobody says how much
				}
				keeps += "," + id + share
				a.Week = min(a.Week, (100-a.Keeps)*draw.Float64()+5)
			}
			spare := 0.0
			if a.Codex {
				spare = 5 // at the limit itself Codex hears of no other account (step 19)
			}
			if draw.IntN(6) == 0 {
				a.Week = 100 - a.Keeps - spare - 0.5 - 4*draw.Float64()
			}
			if claims != "1" && draw.IntN(2) == 0 { // nearly used up, and lost first
				a.Week, a.WeekRolls = 100-a.Keeps-spare-1.2-3*draw.Float64(), l.began.Add(minutes(26*60, 40*60))
				a.Resets = []*Reset{{ID: "saved-" + a.Name, Ends: a.WeekRolls.Add(minutes(24*60, 30*24*60))}}
			}
			all = append(all, a)
		}
		return all, "SUBROUTER_RESERVED_ACCOUNTS=" + strings.TrimPrefix(keeps, ",")
	}
	var all []*Account
	machine := func(name, accounts string) (*Machine, []*Account) {
		mine, keeps := some(accounts)
		m := l.machine(name, keeps, "SUBROUTER_AUTO_RESET="+claims, "SUBROUTER_SHARED_CLIENTS="+map[string]string{"one": "two", "two": "one"}[name])
		must(os.WriteFile(filepath.Join(m.home, ".subrouter/admission.json"), []byte(`{"limit":64}`), 0o600)) // else turns wait for each other: the boxes have a larger one too
		m.writes(func(set map[string]any) { set["turns"] = 64 })
		all = append(all, mine...)
		return m, mine
	}
	var hold, doors []*Machine
	switch draw.IntN(3) {
	case 0:
		mac, mine := machine("mac", "a")
		mac.up()
		mac.hold(mine...)
		hold, doors = []*Machine{mac}, []*Machine{mac}
	case 1:
		mac, mine := machine("mac", "m")
		box, theirs := machine("box", "b")
		box.box()
		mac.up()
		box.up()
		mac.hold(mine...)
		box.hold(theirs...)
		mac.knows(box)
		hold, doors = []*Machine{mac, box}, []*Machine{mac}
	case 2:
		one, first := machine("one", "b")
		two, second := machine("two", "c")
		one.box().up()
		two.box().up()
		one.hold(first...)
		two.hold(second...)
		one.knows(two)
		two.knows(one)
		hold, doors = []*Machine{one, two}, []*Machine{l.rented("here", one, two)}
	}
	at := func(a *Account) *Machine { return l.machines[a.machine-1] }

	salt := draw.Uint64()
	l.fault = func(turn string, try int) Answer {
		return Answer{Slow: 2 * time.Second, Drips: time.Duration(8+40*drawn(salt, turn, try)) * time.Second} // it begins soon, and lasts for minutes
	}
	var busy sync.WaitGroup
	burst := 0
	comes := func(own *rand.Rand, like *Account) { // some chats of one kind begin at about the same time
		n, model, spread := 2+own.IntN(12), opus, []int{1, 20, 200}[own.IntN(3)]
		burst++
		if own.IntN(4) == 0 {
			model = fable
		}
		if like.Codex {
			model = gpt
		}
		for i := range n {
			chat, socket := doors[0].chat(fmt.Sprintf("b%dc%d", burst, i), model), like.Codex && own.IntN(2) == 0
			begins, turns, its := time.Duration(own.IntN(spread*1000))*time.Millisecond, 1+own.IntN(5), rand.New(rand.NewPCG(own.Uint64(), 1))
			var helper *Chat // a subagent, which has a place of its own and often another model
			if !like.Codex && own.IntN(4) == 0 {
				helper = doors[0].chat(chat.name+"-helper", []string{opus, fable}[own.IntN(2)], "X-Claude-Code-Agent-Id", "helper")
				helper.session = chat.name
			}
			busy.Go(func() {
				defer chat.ends()
				time.Sleep(begins)
				for range turns {
					l.tick()
					chat.sent(its, socket, false)
					if helper != nil {
						helper.turn()
					}
					time.Sleep(time.Duration(3+its.IntN(40)) * time.Second)
				}
			})
		}
	}
	silent := func(accounts []*Account, d time.Duration) {
		now := time.Now()
		for _, a := range accounts {
			l.tape.line("==== the usage page of %s is silent for %v", a.Name, d)
			l.set(a.Name, func(a *Account) { a.Refused = append(a.Refused, span{now, now.Add(d)}) })
		}
	}
	uses := func(a *Account, used float64, refills time.Duration) {
		l.set(a.Name, func(a *Account) {
			if a.Five < 50 { // else everybody has heard already when they refill
				a.FiveRolls = time.Now().Add(refills)
			}
			a.Five = max(a.Five, used)
		})
	}
	next := func(model string) *Account { // whose week is lost first
		l.mu.Lock()
		defer l.mu.Unlock()
		var first *Account
		for _, a := range all {
			if a.can(model, time.Now()) && (first == nil || a.WeekRolls.Before(first.WeekRolls)) {
				first = a
			}
		}
		if first == nil {
			first = all[0]
		}
		return first
	}
	for range 8 + draw.IntN(4) {
		when, own := minutes(5, 11*60), rand.New(rand.NewPCG(draw.Uint64(), 2))
		busy.Go(func() {
			time.Sleep(when)
			model := opus
			if codex && own.IntN(2) == 0 {
				model = gpt
			}
			a := next(model)
			if own.IntN(5) > 0 { // somebody has used most of its five hours elsewhere, and they refill soon, or late
				most := map[bool]float64{false: 34, true: 12}[a.Codex]
				refill := time.Duration(12+own.IntN(28)) * time.Minute
				if own.IntN(4) == 0 {
					refill += time.Duration(own.IntN(150)) * time.Minute
				}
				uses(a, 60+most*own.Float64(), refill)
				l.tape.line("==== somebody has used %.0f%% of the five hours of %s, until %s", a.Five, a.Name, a.FiveRolls.UTC().Format("15:04"))
				if own.IntN(2) == 0 {
					at(a).settle()
				}
				if left := time.Until(a.FiveRolls); own.IntN(3) == 0 && left < 20*time.Minute { // they are full again before anybody can read that
					time.Sleep(left - 6*time.Minute)
					silent([]*Account{a}, 20*time.Minute)
					time.Sleep(6*time.Minute + 5*time.Second)
				} else {
					time.Sleep(time.Duration(4+own.IntN(4)) * time.Minute)
				}
			}
			comes(own, a)
			if own.IntN(3) == 0 && !a.Codex && a.machine == doors[0].id { // its five hours are used up under them, and all have to go on elsewhere
				time.Sleep(time.Duration(2+own.IntN(5)) * time.Minute)
				uses(a, 100, time.Duration(30+own.IntN(90))*time.Minute)
				l.tape.line("==== the five hours of %s are used up, until %s", a.Name, a.FiveRolls.UTC().Format("15:04"))
			}
		})
	}
	for range 1 + draw.IntN(3) {
		when, own := minutes(5, 9*60), rand.New(rand.NewPCG(draw.Uint64(), 3))
		a, ends := all[draw.IntN(len(all))], draw.IntN(3) == 0
		busy.Go(func() {
			time.Sleep(when)
			empty := own.IntN(3) > 0
			c.puts(at(a), a, time.Duration(20+own.IntN(300))*time.Minute, empty)
			time.Sleep(time.Duration(own.IntN(20)) * time.Minute)
			if own.IntN(3) > 0 {
				quiet := []*Account{a}
				if own.IntN(2) == 0 {
					quiet = all
				}
				d := time.Duration(5+own.IntN(55)) * time.Minute
				silent(quiet, d)
				time.Sleep(d + time.Duration(8+own.IntN(20))*time.Minute)
			}
			comes(own, a)
			if ends && a.Keeps == 0 {
				time.Sleep(time.Duration(10+own.IntN(60)) * time.Minute)
				l.tape.line("==== its owner uses up %s", a.Name)
				l.set(a.Name, func(a *Account) { a.Week = 100 })
				time.Sleep(20 * time.Minute)
				comes(own, a)
			}
		})
	}
	for range draw.IntN(3) {
		when, m, how := minutes(5, 11*60), hold[draw.IntN(len(hold))], draw.IntN(2)
		busy.Go(func() {
			time.Sleep(when)
			[]func(){m.deploy, m.restart}[how]()
		})
	}
	if draw.IntN(4) > 0 { // somebody looks. A daemon that nobody asks reads less often
		go func() {
			for hold[0].gone.IsZero() {
				c.reads(hold)
				time.Sleep(2 * time.Minute)
			}
		}()
	}
	go func() { // a wish until an account is empty ends when its provider says so
		for {
			time.Sleep(time.Minute)
			l.mu.Lock()
			for i := range c.wishes {
				if f, a := &c.wishes[i], l.World.account(c.wishes[i].account); f.empty && f.over.IsZero() && len(a.heard) > 0 && a.heard[len(a.heard)-1].week >= 100 {
					f.over = time.Now()
				}
			}
			l.mu.Unlock()
		}
	}()
	busy.Wait()
	for _, m := range hold {
		m.gone = time.Now()
	}
}
