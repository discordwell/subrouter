package poolsim

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// Games are n made-up weeks: pools of 2, 5 and 30 Claude accounts and a few
// Codex ones, used lightly or far beyond what they hold, with and without saved
// resets, each with up to three surprises at any time. They keep a policy from
// being fitted to one owner's pool and one week. The same seed always draws the
// same games.
func Games(n int, seed uint64) []Scenario {
	out := make([]Scenario, n)
	for i := range out {
		out[i] = game(i, rand.New(rand.NewPCG(seed, uint64(i))))
	}
	return out
}

// surprises are what a game draws from, each at a time of its own.
var surprises = []struct {
	name string
	// lasts is how many hours of the run it needs after it, so that what it
	// hands out is used or lost before the end.
	lasts int
	do    func(sc *Scenario, draw *rand.Rand) func(*world)
}{
	{"Claude refills early", 0, func(*Scenario, *rand.Rand) func(*world) { return restartAll(claude) }},
	{"Codex refills early", 0, func(*Scenario, *rand.Rand) func(*world) { return restartAll(codex) }},
	{"rolls move", 0, func(_ *Scenario, draw *rand.Rand) func(*world) {
		return moveRolls(claude, time.Duration(draw.IntN(97)-48)*time.Hour)
	}},
	{"Claude resets for a day", 24, func(*Scenario, *rand.Rand) func(*world) {
		return grant(claude, accounts.ResetKindClaudeWeek, 24*time.Hour, false)
	}},
	{"Claude resets for three days", 72, func(*Scenario, *rand.Rand) func(*world) {
		return grant(claude, accounts.ResetKindClaudeWeek, 72*time.Hour, false)
	}},
	{"Codex resets for three days", 72, func(*Scenario, *rand.Rand) func(*world) {
		return grant(codex, accounts.ResetKindCodexRateLimits, 72*time.Hour, true)
	}},
	{"a five-hour window", 0, func(*Scenario, *rand.Rand) func(*world) {
		return addMeter(claude, Meter{Name: FiveHourMeter, Size: sessionShare, Window: fiveHour})
	}},
	{"an Opus limit", 0, func(*Scenario, *rand.Rand) func(*world) {
		return addMeter(claude, Meter{Name: "opus", Model: Opus, Size: 0.3, Window: week})
	}},
	{"claims restart the clock", 0, func(*Scenario, *rand.Rand) func(*world) { return restartAtClaim(claude) }},
	{"readings stop for three hours", 0, func(*Scenario, *rand.Rand) func(*world) { return staleReadings(3 * time.Hour) }},
	{"a box is away for three hours", 0, func(*Scenario, *rand.Rand) func(*world) { return daemonDown("box-1", 3*time.Hour) }},
	{"a reset is claimed by hand", 0, func(sc *Scenario, draw *rand.Rand) func(*world) { return claimByHand(draw.IntN(len(sc.Accounts))) }},
	{"every daemon restarts", 0, func(*Scenario, *rand.Rand) func(*world) { return forgetAll }},
}

func game(i int, draw *rand.Rand) Scenario {
	pick := func(of ...float64) float64 { return of[draw.IntN(len(of))] }
	hours := func(from, to int) time.Duration { return time.Duration(from+draw.IntN(to-from)) * time.Hour }
	start := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	sc := Scenario{Name: fmt.Sprintf("game %d", i), Start: start, Length: week}
	claudes := int(pick(2, 5, 30))
	codexes := max(1, claudes/4)
	resets := draw.IntN(3) > 0
	expires := start.Add(hours(20, 160))
	boxes := []string{home, "box-1", "box-2"}
	for n := range claudes + codexes {
		a := Account{ID: fmt.Sprintf("account-%02d", n), Provider: claude, Daemon: boxes[n%len(boxes)]}
		size, used, rolls := 1.0, draw.Float64(), start.Add(hours(1, 168))
		if n >= claudes {
			a.Provider, size = codex, pick(1, 1, 1, 15)
		}
		a.Meters = []Meter{{Name: WeekMeter, Size: size, Used: used * size, Window: week, Rolls: rolls}}
		history := past{week: steady(used, rolls.Sub(start)), fable: make([]float64, pastHours+1)}
		if a.Provider == claude {
			fable := used * draw.Float64()
			a.Meters = append(a.Meters, Meter{Name: FableMeter, Model: Fable, Size: fableShare, Used: fable * fableShare, Window: week, Rolls: rolls})
			history.fable = steady(fable, rolls.Sub(start))
		} else if size == 1 {
			a.Meters = append(a.Meters, Meter{Name: FiveHourMeter, Size: sessionShare, Window: fiveHour})
		}
		if resets {
			kind, restarts := accounts.ResetKindClaudeWeek, false
			if a.Provider == codex {
				kind, restarts = accounts.ResetKindCodexRateLimits, true
			}
			a.hold(Reset{Kind: kind, Expires: expires, since: start.Add(-time.Hour), restarts: restarts})
		}
		sc.Accounts = append(sc.Accounts, a)
		sc.past = append(sc.past, history)
	}
	const recordedHours, weekHours = 682, 168
	shape := trace(draw.IntN(recordedHours-weekHours), weekHours)
	load := map[accounts.Provider]float64{claude: pick(0.3, 0.7, 1, 1.5, 3), codex: pick(0.3, 0.7, 1, 1.5, 3)}
	fableAsked := draw.IntN(3) > 0
	size := map[accounts.Provider]float64{}
	for _, a := range sc.Accounts {
		size[a.Provider] += a.Week().Size
	}
	sum := map[accounts.Provider]float64{claude: shape.sum(Opus, weekHours), codex: shape.sum(Codex, weekHours)}
	if !fableAsked {
		for h, v := range shape[Fable] {
			shape[Opus][h], shape[Fable][h] = shape[Opus][h]+v, 0
		}
	}
	sc.Demand = shape.scaled(func(model string, _ int) float64 {
		return load[ProviderOf(model)] * size[ProviderOf(model)] / max(sum[ProviderOf(model)], 1)
	})
	about := []string{fmt.Sprintf("%d Claude at %.1fx, %d Codex at %.1fx", claudes, load[claude], codexes, load[codex])}
	if resets {
		about = append(about, fmt.Sprintf("resets for %.0fh", expires.Sub(start).Hours()))
	}
	for _, k := range draw.Perm(len(surprises))[:draw.IntN(4)] {
		at := hours(1, 160-surprises[k].lasts)
		sc.Events = append(sc.Events, Event{at, surprises[k].do(&sc, draw)})
		about = append(about, fmt.Sprintf("%s at %.0fh", surprises[k].name, at.Hours()))
	}
	sc.Seed = draw.Uint64()
	sc.About = strings.Join(about, ", ")
	return sc
}

// pastHours is how much history a made-up account has.
const pastHours = 48

// steady is the hourly readings of a meter that filled evenly to used since its
// window opened, left before its end.
func steady(used float64, left time.Duration) []float64 {
	out := make([]float64, pastHours+1)
	open := (week - left).Hours()
	for i := range out {
		if since := open - float64(len(out)-1-i); since > 0 {
			out[i] = used * since / open
		}
	}
	return out
}

// claimByHand spends the next reset of the first account from i on that holds
// one, which no policy asked for.
func claimByHand(i int) func(*world) {
	return func(w *world) {
		for _, a := range slices.Concat(w.accounts[i:], w.accounts[:i]) {
			if len(a.Resets) > 0 {
				book := w.books[a.Provider]
				book.Claims++
				book.GivenBack += a.claim(w.now)
				return
			}
		}
	}
}

// forgetAll restarts every daemon: a policy that keeps a history starts anew.
func forgetAll(w *world) { w.forgotten = true }
