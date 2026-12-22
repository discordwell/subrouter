package poolsim

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// An OrdinaryPool is what a person has who is not this fork's owner: one to five
// subscriptions on one machine, all with five-hour windows.
type OrdinaryPool struct {
	Name     string
	Provider accounts.Provider
	// Sizes are the accounts' weeks. Claude's go by the names of the plans, and
	// Codex Pro was measured at 13 to 15.5 Plus weeks.
	Sizes []float64
	// Pace is how fast a session burns (Scenario.Pace).
	Pace float64
}

// The sizes of the plans, in weeks of a Max 20x and of a Codex Plus account.
const (
	claudePro, max5x, max20x = 0.05, 0.25, 1
	codexPlus, codexPro      = 1, 15
)

// OrdinaryPools are the pools compared. A session burns the 1.5% of a Max 20x
// week an hour that the router measured, so it empties a Max 5x five-hour window
// in under three hours. People with nothing but Pro plans are taken to run a
// smaller model, a fifth of that, and people with a Codex Pro plan a session five
// times as large.
var OrdinaryPools = []OrdinaryPool{
	{"1 Pro", claude, []float64{claudePro}, 0.2},
	{"1 Max 5x", claude, []float64{max5x}, 1},
	{"1 Max 20x", claude, []float64{max20x}, 1},
	{"2 Pro", claude, []float64{claudePro, claudePro}, 0.2},
	{"2 Max 5x", claude, []float64{max5x, max5x}, 1},
	{"2 Max 20x", claude, []float64{max20x, max20x}, 1},
	{"Pro + Max 5x", claude, []float64{claudePro, max5x}, 1},
	{"Max 5x + Max 20x", claude, []float64{max5x, max20x}, 1},
	{"3 Max 5x", claude, []float64{max5x, max5x, max5x}, 1},
	{"Pro + Max 5x + Max 20x", claude, []float64{claudePro, max5x, max20x}, 1},
	{"5 Max 20x", claude, []float64{max20x, max20x, max20x, max20x, max20x}, 1},
	{"5 mixed Claude", claude, []float64{claudePro, max5x, max5x, max20x, max20x}, 1},
	{"1 Plus", codex, []float64{codexPlus}, 1},
	{"1 Codex Pro", codex, []float64{codexPro}, 5},
	{"2 Plus", codex, []float64{codexPlus, codexPlus}, 1},
	{"Plus + Codex Pro", codex, []float64{codexPlus, codexPro}, 5},
	{"2 Codex Pro", codex, []float64{codexPro, codexPro}, 5},
	{"3 Plus", codex, []float64{codexPlus, codexPlus, codexPlus}, 1},
	{"5 Plus", codex, []float64{codexPlus, codexPlus, codexPlus, codexPlus, codexPlus}, 1},
	{"5 mixed Codex", codex, []float64{codexPlus, codexPlus, codexPlus, codexPro, codexPro}, 5},
}

// Uses are how much people ask for, in times of what their accounts refill.
var Uses = map[string]float64{"light": 0.4, "steady": 0.9, "heavy": 1.6}

// Surprises are what may happen to an ordinary pool, "" nothing.
var Surprises = map[string]func(sc *Scenario, draw *rand.Rand) []Event{
	"": func(*Scenario, *rand.Rand) []Event { return nil },
	"window fills": func(sc *Scenario, draw *rand.Rand) []Event {
		var out []Event
		for day := range ordinaryDays {
			at := time.Duration(24*day+9+draw.IntN(9)) * time.Hour
			out = append(out, Event{at, fillFiveHours(draw.IntN(len(sc.Accounts)))})
		}
		return out
	},
	"stale reading": func(_ *Scenario, draw *rand.Rand) []Event {
		var out []Event
		for day := range ordinaryDays {
			at := time.Duration(24*day+9+draw.IntN(7)) * time.Hour
			out = append(out, Event{at, staleReadings(3 * time.Hour)})
		}
		return out
	},
	"dead login": func(sc *Scenario, draw *rand.Rand) []Event {
		return []Event{{time.Duration(24+draw.IntN(240)) * time.Hour, loginDies(draw.IntN(len(sc.Accounts)), 48*time.Hour)}}
	},
	"early reset": func(sc *Scenario, draw *rand.Rand) []Event {
		return []Event{{time.Duration(48+draw.IntN(192)) * time.Hour, restartAll(sc.Accounts[0].Provider)}}
	},
}

const ordinaryDays = 14

// Draw is two made-up weeks of the pool, used use times what it refills. With
// saved, each account holds a reset that lapses between the third day and the
// twelfth. The same n and seed always draw the same weeks, whatever the surprise.
func (o OrdinaryPool) Draw(use float64, saved bool, surprise string, seed uint64, n int) Scenario {
	draw := rand.New(rand.NewPCG(seed, uint64(n)))
	start := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC) // a Monday
	sc := Scenario{Name: fmt.Sprintf("%s, draw %d", o.Name, n), Start: start, Length: ordinaryDays * 24 * time.Hour, Pace: o.Pace, Seed: draw.Uint64()}
	expires := start.Add(time.Duration(72+draw.IntN(216)) * time.Hour)
	total := 0.0
	for i, size := range o.Sizes {
		left := time.Duration(1+draw.IntN(167)) * time.Hour
		used := min(1, min(1, use)*(1-left.Hours()/week.Hours())*(0.6+0.8*draw.Float64()))
		a := Account{ID: fmt.Sprintf("account-%d", i+1), Provider: o.Provider, Daemon: home,
			Meters: []Meter{{Name: WeekMeter, Size: size, Used: used * size, Window: week, Rolls: start.Add(left)}}}
		if o.Provider == claude {
			a.Meters = append(a.Meters, Meter{Name: FableMeter, Model: Fable, Size: fableShare * size, Used: used * fableShare * size / 3, Window: week, Rolls: start.Add(left)})
		}
		a.Meters = append(a.Meters, Meter{Name: FiveHourMeter, Size: sessionShare * size, Window: fiveHour})
		if saved {
			kind := accounts.ResetKindClaudeWeek
			if o.Provider == codex {
				kind = accounts.ResetKindCodexRateLimits
			}
			a.hold(Reset{Kind: kind, Expires: expires, restarts: o.Provider == codex})
		}
		sc.Accounts = append(sc.Accounts, a)
		sc.past = append(sc.past, past{week: steady(used, left), fable: steady(used/3, left)})
		total += size
	}
	sc.Demand = workingDays(o.Provider, draw).scaled(func(string, int) float64 { return use * total * ordinaryDays / 7 })
	sc.Events = Surprises[surprise](&sc, draw)
	return sc
}

// workingDays is one unit of demand spread as a person works: from nine to
// seven and some evenings, with breaks, days busier than others, and little at
// the weekend. Half the people do a third of their Claude work in Fable.
func workingDays(provider accounts.Provider, draw *rand.Rand) Curve {
	hours := make([]float64, ordinaryDays*24)
	sum := 0.0
	for day := range ordinaryDays {
		busy := math.Exp(0.5 * draw.NormFloat64())
		if day%7 >= 5 {
			busy *= 0.3
		}
		for hour := 9; hour < 23; hour++ {
			at := busy
			if hour >= 19 {
				at *= 0.4
			}
			if draw.Float64() < 0.25 {
				at = 0
			}
			hours[24*day+hour] = at
			sum += at
		}
	}
	for i := range hours {
		hours[i] /= sum
	}
	if provider == codex {
		return Curve{Codex: hours}
	}
	c := Curve{Fable: slices.Clone(hours), Opus: hours}
	return c.mixed([]float64{0, 1.0 / 3}[draw.IntN(2)]).scaled(func(string, int) float64 { return 0.5 })
}
