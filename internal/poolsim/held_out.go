package poolsim

import (
	"fmt"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// heldOut are the scenarios written after internal/budget and not used to tune
// it. They start from the live pool.
func (sc Scenario) heldOut() []Scenario {
	const hour = time.Hour
	at := func(name, about string, by func(model string, hour int) float64, events ...Event) Scenario {
		out := sc
		out.Name, out.About, out.Events, out.Demand = name, about, events, sc.Demand.scaled(by)
		return out
	}
	twice := func(string, int) float64 { return 2 }

	fanned := at("fanned out", "half of the work is sessions of 20 conversations that stay together and move together", twice)
	fanned.Fanned = 0.5

	rush := at("fable rush", "a new Fable takes over all of Claude's work after a day", twice)
	for h := 24; h < len(rush.Demand[Fable]); h++ {
		rush.Demand[Fable][h], rush.Demand[Opus][h] = rush.Demand[Fable][h]+rush.Demand[Opus][h], 0
	}

	noon := at("one rush a day", "each day's work arrives within three hours", twice)
	for _, hours := range noon.Demand {
		for day := 0; day < len(hours); day += 24 {
			total := 0.0
			for _, v := range hours[day : day+24] {
				total += v
			}
			clear(hours[day : day+24])
			for h := day + 12; h < day+15; h++ {
				hours[h] = total / 3
			}
		}
	}
	return []Scenario{
		at("quiet, then loud", "next to nothing for 60 h, then five times last week's demand", func(_ string, hour int) float64 {
			if hour < 60 {
				return 0.15
			}
			return 5
		}),
		at("claims fail at the end", "no claim goes through in the last 25 minutes before the Claude resets lapse", twice,
			Event{83*hour + 5*time.Minute, refuseClaims(time.Hour)}),
		at("claims fail for a day", "no claim goes through from the first day to the second", twice, Event{24 * hour, refuseClaims(24 * hour)}),
		at("resets withdrawn", "after two days every reset turns out to end 12 h later", twice,
			Event{48 * hour, withdraw(claude, 12*hour)}, Event{48 * hour, withdraw(codex, 12*hour)}),
		at("a box is lost", "one box and its ten accounts are gone for good after 20 h", twice, Event{20 * hour, daemonDown("box-1", 2*week)}),
		fanned, rush, noon,
		mixedPlans(sc.Start, sc.Demand),
	}
}

// mixedPlans is one person's five accounts of three sizes, all with five-hour
// windows, and a reset nobody knew of.
func mixedPlans(start time.Time, shape Curve) Scenario {
	const lasts = 48 * time.Hour
	sc := Scenario{Name: "mixed plans", Start: start, Length: 2 * week,
		About: "two Max 20x, two Max 5x and a Pro, with five-hour windows; after 40 h each gets a reset good for two days",
		Events: []Event{
			{40 * time.Hour, grant(claude, accounts.ResetKindClaudeWeek, lasts, false)},
			{40 * time.Hour, grant(codex, accounts.ResetKindCodexRateLimits, lasts, true)},
		}}
	total := map[accounts.Provider]float64{}
	for i, size := range []float64{1, 0.25, 1, 0.05, 0.25} {
		left := time.Duration(20+31*i) * time.Hour
		rolls, used := start.Add(left), 0.8*(1-float64(left)/float64(week))
		for _, provider := range []accounts.Provider{claude, codex} {
			a := Account{ID: fmt.Sprintf("%s-%02d", provider, i+1), Provider: provider, Daemon: home, Meters: []Meter{
				{Name: WeekMeter, Size: size, Used: used * size, Window: week, Rolls: rolls}}}
			if provider == claude {
				a.Meters = append(a.Meters, Meter{Name: FableMeter, Model: Fable, Size: fableShare * size, Used: used * fableShare * size / 2, Window: week, Rolls: rolls})
			}
			a.Meters = append(a.Meters, Meter{Name: FiveHourMeter, Size: sessionShare * size, Window: fiveHour})
			sc.Accounts = append(sc.Accounts, a)
			sc.past = append(sc.past, past{week: steady(used, left), fable: steady(used/2, left)})
			total[provider] += size
		}
	}
	sc.Demand = shape.scaled(func(model string, _ int) float64 {
		return 1.1 * total[ProviderOf(model)] / shape.sum(model, 168)
	}).repeated(2)
	return sc
}
