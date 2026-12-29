package poolsim

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
)

// A Rule is another way for home to count its own accounts than twice, to be compared
// with it. The router knows none of it.
type Rule struct {
	// Double counts home's own accounts twice, as the router does.
	Double bool
	// Ahead is how many hours before its loss a home account's budget counts as lost.
	Ahead float64
	// Quiet measures Ahead: by how many hours of usual work home's own agents left out
	// more than all together, in the day of the past month that was at that share of
	// all days, 1 for the worst. A source without a week of history counts as gone for
	// the whole day.
	Quiet float64
	// First gives home's accounts these 24 hours until there is a week of history.
	First bool
	// NoExpiry leaves out the double of an account whose saved reset expires first.
	NoExpiry bool

	// Load is how many sessions an account takes.
	Load Load

	hour  int
	ahead map[accounts.Provider]float64
}

// A Load is how many sessions a Claude account takes. Without a Gate the simulator's own
// accounts take as many as the budget has them.
type Load struct {
	// Gate is the most that the daemon lets an account of the standard plan take: its turns
	// at once and one (internal/proxy's mostSessions).
	Gate float64
	// Hours is how long each session is taken to go on, zero for as long as they are
	// measured to, and Times how many times what is measured counts, once when it is zero.
	Hours, Times float64
	// Lull has an account take on its last day no more than spend what it has left by the
	// time the work may fail: so many hours before its loss as a day of the past month
	// lacked of its usual work until then, on the day at this share of all. The usual
	// number is always taken.
	Lull float64
	// Group has the accounts that end within a day take what spends the budget of them all,
	// counted as with Lull, on whichever of them it runs, and nothing past that.
	Group bool
	// Even has a session go to the one that has the fewest for what it has left and for how
	// long, in place of the one that ends first, among those that end within the same so many
	// hours of the clock.
	Even float64
	// Weeks leaves out of the accounts that end those that a saved reset ends.
	Weeks bool
	// Plain has Even count to the loss itself, and not to when the work may fail.
	Plain bool
}

// loads is a Load at work.
type loads struct {
	Load
	group   map[string]ending
	most    float64 // sessions on the whole group
	hour    int
	missing []float64 // by the length of the time until the loss, in hours
}

// ending is an account that loses its budget within a day.
type ending struct {
	// needs is how many sessions spend what it has left before the work may fail.
	needs float64
	at    time.Time
}

// observe finds the accounts that end within a day, and how many sessions spend what
// they have.
func (l *loads) observe(b *Budget, p *Pool) {
	if l == nil || l.Gate == 0 {
		return
	}
	type member struct {
		id                string
		until, left, burn float64
		at                time.Time
	}
	var ends []member
	for _, a := range p.Accounts {
		if a.Provider != claude || a.Down {
			continue
		}
		holds := b.account(p, a)
		w, lost := holds.Meters[0], holds.Loss("", p.Now)
		until, left := lost.At.Sub(p.Now).Hours(), lost.Share*w.Size-holds.Kept
		if !lost.At.IsZero() && until > 0 && until <= wholeDay && left > 0.01 && holds.Burn > 0 && !(l.Weeks && lost.Expiry) {
			ends = append(ends, member{a.ID, until, left, holds.Burn, lost.At})
		}
	}
	slices.SortStableFunc(ends, func(x, y member) int { return cmp.Compare(x.until, y.until) })
	l.group, l.most = map[string]ending{}, 0
	left := 0.0
	for _, m := range ends {
		in := max(1, m.until-l.lacks(p, m.until))
		needs := m.left / (m.burn * in)
		if l.Plain {
			needs = m.left / (m.burn * m.until)
		}
		l.group[m.id] = ending{needs, m.at}
		left += m.left / m.burn
		l.most = max(l.most, left/in)
	}
}

// put sets what the account says of its sessions, by which budget.Account.Most takes the
// number wanted.
func (l *loads) put(a *budget.Account, p *Pool) {
	if l == nil || l.Gate == 0 {
		return
	}
	size := a.Meters[0].Size
	a.Hours = cmp.Or(l.Hours, a.Hours*cmp.Or(l.Times, 1))
	limit := l.Gate * size
	if end, ok := l.group[a.ID]; ok {
		switch {
		case l.Lull > 0 && !l.Group:
			limit = min(limit, max(budget.UsualSessions*size, end.needs))
		case l.Group:
			on := 0
			for _, other := range p.Accounts {
				if _, ok := l.group[other.ID]; ok {
					on += other.Live
				}
			}
			if float64(on) >= l.most {
				limit = float64(a.Sessions)
			}
		}
	}
	a.Cap = max(1, int(math.Ceil(limit)))
}

// compare orders two offers as the router does, but for an even load on what ends.
func (l *loads) compare(x, y budget.Offer, now time.Time) int {
	if l != nil && l.Even > 0 && x.Standing == budget.Open && y.Standing == budget.Open {
		a, inA := l.group[x.ID]
		b, inB := l.group[y.ID]
		switch {
		case inA && inB:
			near := time.Duration(l.Even * float64(time.Hour))
			return cmp.Or(a.at.Truncate(near).Compare(b.at.Truncate(near)), cmp.Compare(float64(x.Sessions+1)/a.needs, float64(y.Sessions+1)/b.needs))
		case inA:
			return -1
		case inB:
			return 1
		}
	}
	return budget.Compare(x, y, now)
}

// lacks is how many hours of usual work can be missing in that many hours.
func (l *loads) lacks(p *Pool, hours float64) float64 {
	here, there := p.Came[workOf(home, claude)], p.Came[workOf(elsewhere, claude)]
	if l.missing == nil || len(here) >= l.hour+6 {
		l.hour, l.missing = len(here), make([]float64, wholeDay+1)
		all := together(here, there)
		for n := 1; n <= wholeDay; n++ {
			l.missing[n] = missing(all, cmp.Or(l.Lull, 0.95), n)
		}
	}
	n := int(math.Ceil(hours))
	return l.missing[n] * hours / float64(n)
}

func together(here, there []float64) []float64 {
	all := slices.Clone(here)
	for i := range all {
		all[i] += there[i]
	}
	return all
}

// workOf names where work comes from and whose accounts it needs.
func workOf(from string, provider accounts.Provider) string {
	return cmp.Or(from, home) + " " + string(provider)
}

const wholeDay = 24

// seen is the offer as the rule has home see it. What is lost within a day goes first
// wherever it is, under every rule.
func (r *Rule) seen(o budget.Offer, own bool, provider accounts.Provider, p *Pool) budget.Offer {
	if r == nil {
		return o.SeenHere(own)
	}
	expiry := o.Loss.Expiry && !r.NoExpiry
	if own && r.Double || expiry {
		o.Times = 2 * cmp.Or(o.Times, 1)
	}
	if !own || o.Loss.StartBy.IsZero() {
		return o
	}
	ahead, in := r.headStart(provider, p), o.Loss.StartBy.Sub(p.Now)
	if ahead == 0 || in <= wholeDay*time.Hour {
		return o
	}
	if expiry { // the one or the other, as an own account with a reset counts twice and not four times
		if ahead <= in/2 {
			return o
		}
		o.Times /= 2
	}
	o.Loss.StartBy = p.Now.Add(max(in-ahead, wholeDay*time.Hour))
	return o
}

func (r *Rule) headStart(provider accounts.Provider, p *Pool) time.Duration {
	if r.Quiet == 0 {
		return time.Duration(r.Ahead * float64(time.Hour))
	}
	here, there := p.Came[workOf(home, provider)], p.Came[workOf(elsewhere, provider)]
	if r.ahead == nil || r.hour != len(here) {
		r.hour, r.ahead = len(here), map[accounts.Provider]float64{}
	}
	hours, known := r.ahead[provider]
	if !known {
		hours = max(0, missing(here, r.Quiet, wholeDay)-missing(together(here, there), r.Quiet, wholeDay))
		if len(here) <= 7*wholeDay && r.First {
			hours = wholeDay
		}
		r.ahead[provider] = hours
	}
	return time.Duration(hours * float64(time.Hour))
}

// missing is how many of so many hours of usual work can fail to come, by the full hours
// of the last month, in the stretch of that length at that share of all. A busy hour does
// not make up for a quiet one.
func missing(hourly []float64, at float64, length int) float64 {
	hourly = hourly[:max(0, len(hourly)-1)]
	hourly = hourly[max(0, len(hourly)-30*wholeDay):]
	if len(hourly) < 7*wholeDay {
		return float64(length)
	}
	stretches := func(length int, of func(float64) float64) []float64 {
		var out []float64
		sum := 0.0
		for i, v := range hourly {
			sum += of(v)
			if i >= length {
				sum -= of(hourly[i-length])
			}
			if i >= length-1 {
				out = append(out, sum)
			}
		}
		slices.Sort(out)
		return out
	}
	days := stretches(wholeDay, func(v float64) float64 { return v })
	pace := days[len(days)/2] / wholeDay
	if pace <= 0 {
		return float64(length)
	}
	came := stretches(length, func(v float64) float64 { return min(v, pace) / pace })
	return float64(length) - came[min(len(came)-1, int(math.Round((1-at)*float64(len(came)))))]
}

// NewTodayBy is the router as it runs, but for how home counts its own accounts.
func NewTodayBy(rule Rule) *Today {
	t := NewToday()
	t.rule, t.budget.load = &rule, &loads{Load: rule.Load}
	return t
}

// shared has a share of each hour's work come from home and the rest from elsewhere. Home
// is off for the last hours of each day before 08:00 at UTC-7, and does the same work in
// the rest of the week.
func (sc Scenario) shared(share func(hour int) float64, off int, before Curve) Scenario {
	hours := int(sc.Length / time.Hour)
	since := sc.Start.Add(-7 * time.Hour)
	isOff := func(hour int) bool {
		clock := since.Add(time.Duration(hour) * time.Hour).Hour()
		return (clock-8+wholeDay)%wholeDay >= wholeDay-off
	}
	split := func(whole Curve, from int) (here, there Curve) {
		here = whole.scaled(func(_ string, h int) float64 { return share(h + from) })
		there = whole.scaled(func(_ string, h int) float64 { return 1 - share(h+from) })
		for model := range here {
			on, all := 0.0, 0.0
			for h, v := range here[model] {
				if all += v; !isOff(h + from) {
					on += v
				}
			}
			for h := range here[model] {
				if isOff(h + from) {
					here[model][h] = 0
				} else if on > 0 {
					here[model][h] *= all / on
				}
			}
		}
		return here, there
	}
	past := 0
	for _, v := range before {
		past = len(v)
	}
	sc.came = map[string][]float64{}
	if past > 0 {
		here, there := split(before, -past)
		for from, curve := range map[string]Curve{home: here, elsewhere: there} {
			for model, v := range curve {
				at := workOf(from, ProviderOf(model))
				if sc.came[at] == nil {
					sc.came[at] = make([]float64, past)
				}
				for h := range v {
					sc.came[at][h] += v[h]
				}
			}
		}
	}
	sc.Demand, sc.Elsewhere = split(sc.Demand, 0)
	for h := range hours {
		if isOff(h) && (h == 0 || !isOff(h-1)) {
			to := h + 1
			for to < hours && isOff(to) {
				to++
			}
			sc = sc.shut(h, to)
		}
	}
	return sc
}

// shut has the laptop off in these hours: its agents stop and ask for nothing, and nobody
// reaches its accounts.
func (sc Scenario) shut(from, to int) Scenario {
	off := Spell{from, to}
	sc.Shut = append(slices.Clone(sc.Shut), off)
	sc.Demand = sc.Demand.without(off)
	sc.Events = append(slices.Clone(sc.Events), Event{time.Duration(from) * time.Hour, daemonDown(home, time.Duration(to-from)*time.Hour)})
	return sc
}

// gone has nobody ask for anything in these hours. What runs goes on to its end.
func (sc Scenario) gone(from, to int) Scenario {
	sc.Demand, sc.Elsewhere = sc.Demand.without(Spell{from, to}), sc.Elsewhere.without(Spell{from, to})
	return sc
}

func (c Curve) without(off Spell) Curve {
	return c.scaled(func(_ string, h int) float64 {
		if h >= off.From && h < off.To {
			return 0
		}
		return 1
	})
}
