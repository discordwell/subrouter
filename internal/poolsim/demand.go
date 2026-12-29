package poolsim

import (
	"math"
	"math/rand/v2"
	"slices"
	"time"
)

// A Curve is demand by the hour from the start of a run, by model, in weeks of
// budget.
type Curve map[string][]float64

// sum is the demand of the models of m's provider in the first n hours.
func (c Curve) sum(model string, n int) float64 {
	total := 0.0
	for m, hours := range c {
		if ProviderOf(m) == ProviderOf(model) {
			for _, v := range hours[:min(n, len(hours))] {
				total += v
			}
		}
	}
	return total
}

// scaled is the curve with each hour multiplied by by(model, hour).
func (c Curve) scaled(by func(model string, hour int) float64) Curve {
	out := Curve{}
	for model, hours := range c {
		out[model] = slices.Clone(hours)
		for h := range hours {
			out[model][h] *= by(model, h)
		}
	}
	return out
}

// mixed is the curve with share of each hour's Claude work done in Fable.
func (c Curve) mixed(share float64) Curve {
	out := c.scaled(func(string, int) float64 { return 1 })
	for h := range out[Fable] {
		all := out[Fable][h] + out[Opus][h]
		out[Fable][h], out[Opus][h] = share*all, (1-share)*all
	}
	return out
}

// repeated is the curve n times over.
func (c Curve) repeated(n int) Curve {
	out := Curve{}
	for model, hours := range c {
		out[model] = slices.Repeat(hours, n)
	}
	return out
}

// How sessions are drawn. The mean rate, where a scenario does not say another,
// is the router's own measurement of 2026-11-19, 1.5 points of a week an hour
// (PATCHES §72). How long they run is what subagents did on 2026-12-23: 38 minutes
// in the middle, 106 at three quarters and 227 at nine tenths. So most sessions are
// short, and most of the budget goes to the few that run for hours.
const (
	meanRate     = 0.015
	rateSpread   = 0.5
	medianLength = 38 * time.Minute
	lengthSpread = 1.42
	maxLength    = 12 * time.Hour
)

// Lengths is how long sessions run: the one in the middle, how widely the logarithms
// spread, and the most.
type Lengths struct {
	Median time.Duration
	Spread float64
	Most   time.Duration
}

// fanOut is how many conversations a fanned-out session keeps on one account:
// a lead and its subagents.
const fanOut = 20

// sessions draws the work a curve asks for: as each hour's demand falls due,
// sessions start until they cover it. The same curve and seed always draw the
// same sessions. A share of the demand comes fanned out. A session spends rate an
// hour on average.
func (c Curve) sessions(start time.Time, ticks int, seed uint64, fanned, rate float64, lengths Lengths) []Session {
	if fanned > 0 {
		alone := c.scaled(func(string, int) float64 { return 1 - fanned })
		wide := c.scaled(func(string, int) float64 { return fanned / fanOut })
		out := alone.sessions(start, ticks, seed, 0, rate, lengths)
		for _, s := range wide.sessions(start, ticks, seed+1, 0, rate, lengths) {
			s.Rate, s.Width = s.Rate*fanOut, fanOut
			out = append(out, s)
		}
		slices.SortStableFunc(out, func(a, b Session) int { return a.Start.Compare(b.Start) })
		return out
	}
	if lengths == (Lengths{}) {
		lengths = Lengths{medianLength, lengthSpread, maxLength}
	}
	var out []Session
	for i, model := range []string{Fable, Opus, Codex} {
		draw := rand.New(rand.NewPCG(seed, uint64(i)))
		perHour := int(time.Hour / step)
		due := 0.0
		for tick := range ticks {
			if hour := tick / perHour; hour < len(c[model]) {
				due += c[model][hour] / float64(perHour)
			}
			for due > 0 {
				s := Session{Model: model, Width: 1, Start: start.Add(time.Duration(tick) * step),
					Rate:   rate * math.Exp(rateSpread*draw.NormFloat64()-rateSpread*rateSpread/2),
					Length: time.Duration(float64(lengths.Median) * math.Exp(lengths.Spread*draw.NormFloat64()))}
				s.Length = max(step, min(s.Length, lengths.Most).Round(step))
				due -= s.Rate * s.Length.Hours()
				out = append(out, s)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Session) int { return a.Start.Compare(b.Start) })
	return out
}
