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

// A Load is how many sessions a Claude account takes. The simulator's own accounts take as
// many as the budget has them. The daemon's take the usual number, which its gate allows,
// also on the last day (internal/proxy's mostSessions), and it takes each to go on for
// chatHours.
type Load struct {
	// Gated is whether the gate holds.
	Gated bool
	// LastDay is the most on the last day before a loss, as long as those would spend no
	// more than what is left in two hours. Zero is the usual number.
	LastDay float64
	// Quiet takes as many, up to LastDay, as spend what is left so many hours before the
	// loss as a day can lack of the usual work of all, with the meaning of Rule.Quiet.
	Quiet float64

	hour    int
	missing float64
}

// ends is how long the sessions on an account are taken to go on at the least when it is
// filled up, as internal/budget has it.
const ends = 2.0

// put sets what the account says of its sessions, by which budget.Account.Most takes the
// number wanted.
func (l *Load) put(a *budget.Account, p *Pool) {
	if l == nil || !l.Gated {
		return
	}
	const chatHours = 12
	w := a.Meters[0]
	a.Hours, a.Cap = chatHours, max(1, int(math.Ceil(budget.UsualSessions*w.Size)))
	lost := a.Loss("", p.Now)
	until := lost.At.Sub(p.Now).Hours()
	left := w.Left - a.Kept
	if l.LastDay == 0 || lost.At.IsZero() || until <= 0 || until > wholeDay || left <= 0 || a.Burn <= 0 {
		return
	}
	in := ends
	if l.Quiet > 0 {
		in = max(ends, until-l.quiet(p))
	}
	if most := min(l.LastDay*w.Size, left/(a.Burn*in)); most > float64(a.Cap) {
		a.Hours, a.Cap = left/(a.Burn*most), int(math.Ceil(most))
	}
}

func (l *Load) quiet(p *Pool) float64 {
	here, there := p.Came[workOf(home, claude)], p.Came[workOf(elsewhere, claude)]
	if l.hour != len(here) {
		l.hour, l.missing = len(here), missing(together(here, there), l.Quiet)
	}
	return l.missing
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
		hours = max(0, missing(here, r.Quiet)-missing(together(here, there), r.Quiet))
		if len(here) <= 7*wholeDay && r.First {
			hours = wholeDay
		}
		r.ahead[provider] = hours
	}
	return time.Duration(hours * float64(time.Hour))
}

// missing is how many hours of usual work a day can lack, by the full hours of the last
// month, on the day at that share of all. A busy hour does not make up for a quiet one.
func missing(hourly []float64, at float64) float64 {
	hourly = hourly[:max(0, len(hourly)-1)]
	hourly = hourly[max(0, len(hourly)-30*wholeDay):]
	if len(hourly) < 7*wholeDay {
		return wholeDay
	}
	days := func(of func(float64) float64) []float64 {
		var out []float64
		sum := 0.0
		for i, v := range hourly {
			sum += of(v)
			if i >= wholeDay {
				sum -= of(hourly[i-wholeDay])
			}
			if i >= wholeDay-1 {
				out = append(out, sum)
			}
		}
		slices.Sort(out)
		return out
	}
	sums := days(func(v float64) float64 { return v })
	pace := sums[len(sums)/2] / wholeDay
	if pace <= 0 {
		return wholeDay
	}
	came := days(func(v float64) float64 { return min(v, pace) / pace })
	return wholeDay - came[min(len(came)-1, int(math.Round((1-at)*float64(len(came)))))]
}

// NewTodayBy is the router as it runs, but for how home counts its own accounts.
func NewTodayBy(rule Rule) *Today {
	t := NewToday()
	t.rule, t.budget.load = &rule, &rule.Load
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
