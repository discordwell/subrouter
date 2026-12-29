package poolsim

import (
	"embed"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A Scenario is a pool, the demand on it, and what happens to it on the way.
type Scenario struct {
	Name, About string
	Start       time.Time
	Length      time.Duration
	Accounts    []Account
	Demand      Curve
	// Elsewhere is the demand of agents on other machines, which reach the boxes'
	// accounts only. Empty, all work comes from home.
	Elsewhere Curve
	// Shut is when the laptop is off, in order: its agents stop, and nobody reaches
	// its accounts.
	Shut []Spell
	// Watch is the hours whose losses are counted apart (Tally.LostThen).
	Watch Spell
	// came is the work by the hour before the start.
	came map[string][]float64
	// Seed draws other sessions for the same demand.
	Seed   uint64
	Events []Event
	// Fanned is the share of the demand that comes as sessions of fanOut
	// conversations that stay together.
	Fanned float64
	// Burns are what sessions spend an hour, on average, each kind taking an
	// equal share of the demand. Empty is meanRate.
	Burns []float64
	// Lengths is how long sessions run, as subagents did on 2026-12-23 when it is zero.
	Lengths Lengths
	// past is each account's hourly readings before the start, the last one at
	// the start.
	past []past
}

type past struct{ week, fable []float64 }

func (sc Scenario) ticks() int { return int(sc.Length / step) }

// A Spell is a stretch of a run, in hours from its start.
type Spell struct{ From, To int }

func (sc Scenario) sessions() []Session {
	if sc.Elsewhere != nil {
		here, there := sc, sc
		here.Elsewhere, there.Elsewhere, there.Demand, there.Seed = nil, nil, sc.Elsewhere, sc.Seed+1<<40
		out := here.sessions()
		for i := range out {
			for _, off := range sc.Shut {
				if left := sc.Start.Add(time.Duration(off.From) * time.Hour).Sub(out[i].Start); left > 0 {
					out[i].Length = min(out[i].Length, left)
				}
			}
		}
		for _, s := range there.sessions() {
			s.From = elsewhere
			out = append(out, s)
		}
		slices.SortStableFunc(out, func(a, b Session) int { return a.Start.Compare(b.Start) })
		return out
	}
	if len(sc.Burns) == 0 {
		return sc.Demand.sessions(sc.Start, sc.ticks(), sc.Seed, sc.Fanned, meanRate, sc.Lengths)
	}
	share := sc.Demand.scaled(func(string, int) float64 { return 1 / float64(len(sc.Burns)) })
	var out []Session
	for i, rate := range sc.Burns {
		out = append(out, share.sessions(sc.Start, sc.ticks(), sc.Seed+uint64(i)<<32, sc.Fanned, rate, sc.Lengths)...)
	}
	slices.SortStableFunc(out, func(a, b Session) int { return a.Start.Compare(b.Start) })
	return out
}

// before is the pool as it was read every ten minutes before the start.
func (sc Scenario) before() []*Pool {
	const every = 10 * time.Minute
	if len(sc.past) == 0 {
		return nil
	}
	var out []*Pool
	for back := time.Duration(max(0, len(sc.past[0].week)-1)) * time.Hour; back > 0; back -= every {
		p := &Pool{Now: sc.Start.Add(-back)}
		for i, a := range sc.Accounts {
			reading := &Reading{Account: a, At: p.Now}
			reading.Meters = slices.Clone(a.Meters)
			reading.Resets = slices.DeleteFunc(slices.Clone(a.Resets), func(r Reset) bool { return r.since.After(p.Now) })
			for k := range reading.Meters {
				m := &reading.Meters[k]
				switch m.Name {
				case WeekMeter:
					m.Used = readingAt(sc.past[i].week, back) * m.Size
				case FableMeter:
					m.Used = readingAt(sc.past[i].fable, back) * m.Size
				}
				for m.Window >= week && m.Rolls.Add(-m.Window).After(p.Now) {
					m.Rolls = m.Rolls.Add(-m.Window)
				}
			}
			p.Accounts = append(p.Accounts, reading)
		}
		out = append(out, p)
	}
	return out
}

// readingAt is an hourly series back from its last point. Between two points
// it rises evenly; a fall comes at the later one.
func readingAt(hourly []float64, back time.Duration) float64 {
	from := len(hourly) - 1 - int((back+time.Hour-1)/time.Hour)
	since := time.Duration(len(hourly)-1-from)*time.Hour - back
	if rise := hourly[from+1] - hourly[from]; rise > 0 {
		return hourly[from] + rise*since.Hours()
	}
	return hourly[from]
}

// The pool and its demand as recorded, under made-up names.
//
//go:embed data/*.json
var data embed.FS

type savedPool struct {
	Start    time.Time `json:"start"`
	Accounts []struct {
		ID       string            `json:"id"`
		Provider accounts.Provider `json:"provider"`
		Daemon   string            `json:"daemon"`
		Size     float64           `json:"size"`
		Reserve  float64           `json:"reserve"`
		Used     float64           `json:"used"`
		Rolls    time.Time         `json:"rolls"`
		Fable    float64           `json:"fable"`
		FiveHour *struct {
			Used  float64   `json:"used"`
			Rolls time.Time `json:"rolls"`
		} `json:"five_hour"`
		Resets []struct {
			Kind    accounts.ResetKind `json:"kind"`
			Expires time.Time          `json:"expires"`
			// Since is when the account got it, when that was within PastWeek.
			Since time.Time `json:"since"`
		} `json:"resets"`
		PastWeek  []float64 `json:"past_week"`
		PastFable []float64 `json:"past_fable"`
	} `json:"accounts"`
}

const (
	// fableShare is the week a full Fable meter costs, measured on 22 claims.
	fableShare = 0.5
)

// fiveHourShare is the share of its week an account's full five-hour window
// holds, measured on Codex Plus and Claude Max 20x.
var fiveHourShare = map[accounts.Provider]float64{codex: 0.159, claude: 0.22}

// fiveHourOf is the five-hour window of a provider's account whose week is
// size.
func fiveHourOf(provider accounts.Provider, size float64) Meter {
	return Meter{Name: FiveHourMeter, Size: fiveHourShare[provider] * size, Window: fiveHour}
}

func load(name string, into any) {
	raw, err := data.ReadFile("data/" + name)
	if err == nil {
		err = json.Unmarshal(raw, into)
	}
	if err != nil {
		panic("poolsim: " + name + ": " + err.Error())
	}
}

func (s savedPool) scenario() Scenario {
	sc := Scenario{Start: s.Start}
	percents := func(in []float64) []float64 {
		out := make([]float64, len(in))
		for i, v := range in {
			out[i] = v / 100
		}
		return out
	}
	for _, in := range s.Accounts {
		a := Account{ID: in.ID, Provider: in.Provider, Daemon: in.Daemon, Reserve: in.Reserve,
			Meters: []Meter{{Name: WeekMeter, Size: in.Size, Used: in.Used * in.Size, Window: week, Rolls: in.Rolls}}}
		if in.Provider == claude {
			a.Meters = append(a.Meters, Meter{Name: FableMeter, Model: Fable, Size: fableShare, Used: in.Fable * fableShare, Window: week, Rolls: in.Rolls})
		}
		if in.FiveHour != nil {
			m := fiveHourOf(in.Provider, in.Size)
			m.Used, m.Rolls = in.FiveHour.Used*m.Size, in.FiveHour.Rolls
			a.Meters = append(a.Meters, m)
		}
		for _, r := range in.Resets {
			spec, _ := accounts.ResetKindNamed(in.Provider, r.Kind)
			restarts, _ := spec.RestartsClock.Restarts()
			a.hold(Reset{Kind: r.Kind, Expires: r.Expires, since: r.Since, restarts: restarts})
		}
		sc.Accounts = append(sc.Accounts, a)
		sc.past = append(sc.past, past{percents(in.PastWeek), percents(in.PastFable)})
	}
	return sc
}

// trace is the recorded demand from hour from on, n hours of it.
func trace(from, n int) Curve {
	var saved struct{ Claude, Fable, Codex []float64 }
	load("trace.json", &saved)
	if from < 0 {
		from += len(saved.Claude)
	}
	c := Curve{Codex: saved.Codex[from : from+n]}
	for h := from; h < from+n; h++ {
		fable := min(saved.Fable[h], saved.Claude[h])
		c[Fable], c[Opus] = append(c[Fable], fable), append(c[Opus], saved.Claude[h]-fable)
	}
	return c
}

// Scenarios is the table. The first plays the four weeks on record; the rest
// start from the pool as it was read on 2026-12-21, with the demand of the week
// before repeated.
func Scenarios() []Scenario {
	var recorded, live savedPool
	load("recorded.json", &recorded)
	load("live.json", &live)

	const recordedHours = 682 // the 683rd is cut short
	history := recorded.scenario()
	history.Name, history.About = "recorded", "the four weeks on record, with OpenAI's five early restarts"
	history.Length, history.Demand = recordedHours*time.Hour, trace(0, recordedHours)
	for _, at := range []string{"2026-12-02T04:45:00Z", "2026-12-03T07:30:00Z", "2026-12-12T04:20:00Z", "2026-12-14T22:30:00Z", "2026-12-19T22:00:00Z"} {
		when, _ := time.Parse(time.RFC3339, at)
		history.Events = append(history.Events, Event{when.Sub(history.Start), restartAll(codex)})
	}

	const weekHours = 168
	now := live.scenario()
	now.Length, now.Demand = week, trace(-1-weekHours, weekHours)
	at := func(name, about string, times float64, events ...Event) Scenario {
		sc := now
		sc.Name, sc.About, sc.Events = name, about, events
		sc.Demand = now.Demand.scaled(func(string, int) float64 { return times })
		return sc
	}
	const hour = time.Hour
	table := []Scenario{
		history,
		at("live 1x", "the live pool at last week's demand", 1),
		at("live 1.5x", "", 1.5),
		at("live 2x", "", 2),
		at("live 3x", "", 3),
		at("live 4x", "", 4),
		now.ramp("ramp", "a week of the whole pool in 2.5 days, then last week's demand", 60),
		at("grant", "after 12 h every account gets a reset that lasts 24 h", 2,
			Event{12 * hour, grant(claude, accounts.ResetKindClaudeWeek, 24*hour, false)},
			Event{12 * hour, grant(codex, accounts.ResetKindCodexRateLimits, 24*hour, true)}),
		at("early restart", "both providers refill every meter after a day", 2,
			Event{24 * hour, restartAll(claude)}, Event{24 * hour, restartAll(codex)}),
		at("roll moves", "after 12 h every Claude roll comes 36 h sooner", 2, Event{12 * hour, moveRolls(claude, -36*hour)}),
		at("five-hour window", "every Claude account gets one after 6 h", 2,
			Event{6 * hour, addMeter(claude, fiveHourOf(claude, 1))}),
		at("opus meter", "Opus gets a weekly limit of 0.3 of the week after a day", 2,
			Event{24 * hour, addMeter(claude, Meter{Name: "opus", Model: Opus, Size: 0.3, Window: week})}),
		at("reset restarts", "Claude's week reset starts a new week at the claim, which the router does not know", 2,
			Event{0, restartAtClaim(claude)}),
		at("unknown reset", "after 6 h every Claude account gets a reset of no known kind for 3 days", 2,
			Event{6 * hour, grant(claude, accounts.ResetKindUnknown, 72*hour, false)}),
		at("stale readings", "usage cannot be read for an hour, once a day", 2, daily(12*hour, staleReadings(hour))...),
		at("peer away", "one box does not answer for two hours", 2, Event{10 * hour, daemonDown("box-2", 2*hour)}),
		at("away at expiry", "one box does not answer from two hours before the resets lapse to an hour after", 2,
			Event{81*hour + 30*time.Minute, daemonDown("box-2", 3*hour)}),
		at("claimed by hand", "a person claims three resets after an hour, on accounts that roll within a day", 2,
			Event{hour, claimByHand(5)}, Event{hour, claimByHand(8)}, Event{hour, claimByHand(15)}),
		at("daemons restart", "every daemon restarts once a day and forgets what it measured", 2, daily(6*hour, forgetAll)...),
		at("two waves", "a second Claude week reset after 12 h, lasting to the fifth day", 2,
			Event{12 * hour, grant(claude, accounts.ResetKindClaudeWeek, 108*hour, false)}),
	}
	for _, load := range []float64{1, 2, 3} {
		sc := at(fmt.Sprintf("live %gx small", load), "sessions spend 0.004 of a week an hour, as measured on 2026-12-22", load)
		sc.Burns = []float64{smallRate}
		table = append(table, sc)
	}
	table = append(table, lastDay("last day small", "", smallRate), lastDay("last day large", "", largeRate), lastDay("last day mixed", "", smallRate, largeRate))
	for _, times := range []float64{1, 1.5} {
		sc := at(fmt.Sprintf("half fable %gx", times), "half of Claude's demand is Fable, as in the four weeks on record", times)
		sc.Demand = sc.Demand.mixed(0.5)
		table = append(table, sc)
	}
	for _, times := range []float64{1, 2, 3} {
		sc := at(fmt.Sprintf("three weeks %gx", times), "", times)
		sc.Length, sc.Demand = 3*week, sc.Demand.repeated(3)
		table = append(table, sc)
	}
	for _, pool := range []struct {
		n    int
		plan string
		size float64
	}{{2, "", 1}, {5, "", 1}, {30, "", 1}, {2, "Pro ", 0.05}, {4, "Max 5x ", 0.25}} {
		for _, use := range []struct {
			name string
			of   float64
		}{{"light", 0.4}, {"steady", 0.9}, {"heavy", 1.6}} {
			for _, saved := range []bool{false, true} {
				table = append(table, even(pool.n, pool.size, pool.plan+use.name, use.of, saved, now.Start, trace(-1-weekHours, weekHours)))
			}
		}
	}
	return append(append(table, fables()...), now.heldOut()...)
}

// fables are ten accounts that nothing refills within the four days played, for work in
// Fable and in Opus that asks for most of what they hold.
func fables() (out []Scenario) {
	for _, c := range []struct {
		name, about  string
		left         [2]float64 // of the week, on every other account
		used         [2]float64 // of its Fable
		fable        float64    // asked for in all, in even hours
		from, to     int
		opus, opus24 float64 // asked for in all, and in the first day
	}{
		{"fable half spent", "five of ten accounts are out of Fable, and both models ask for all that is left", [2]float64{0.5, 0.5}, [2]float64{1, 0}, 2.5, 0, 96, 2.5, 0.625},
		{"fable from nothing", "a new Fable after a day in which nobody used any, on accounts with a whole week and with a third", [2]float64{0.3, 1}, [2]float64{0, 0}, 3.8, 24, 96, 2.3, 0.575},
		{"fable fades", "Fable runs short for a day, and then nobody uses it and Opus asks for all that is left", [2]float64{0.5, 0.5}, [2]float64{1, 0}, 1.2, 0, 24, 3.7, 0.5},
	} {
		sc := Scenario{Name: c.name, About: c.about, Start: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), Length: 96 * time.Hour, Demand: Curve{}}
		for i := range 10 {
			rolls := sc.Start.Add(time.Duration(97+7*i) * time.Hour)
			sc.Accounts = append(sc.Accounts, Account{ID: fmt.Sprintf("account-%02d", i+1), Provider: claude, Daemon: home, Meters: []Meter{
				{Name: WeekMeter, Size: 1, Used: 1 - c.left[i%2], Window: week, Rolls: rolls},
				{Name: FableMeter, Model: Fable, Size: fableShare, Used: c.used[i%2] * fableShare, Window: week, Rolls: rolls}}})
		}
		for h := range 96 {
			fable, opus := 0.0, c.opus24/24
			if h >= c.from && h < c.to {
				fable = c.fable / float64(c.to-c.from)
			}
			if h >= 24 {
				opus = (c.opus - c.opus24) / 72
			}
			sc.Demand[Fable], sc.Demand[Opus] = append(sc.Demand[Fable], fable), append(sc.Demand[Opus], opus)
		}
		out = append(out, sc)
	}
	return out
}

// What a session spent an hour on average in the two hours of 2026-12-22 and of
// 2026-12-20 that were furthest from meanRate.
const smallRate, largeRate = 0.004, 0.035

// lastDay is 2026-12-22 at 04:20Z: three accounts roll within 11 to 13 hours
// with most of a week left, ten others in two to three days, and there is more
// work than the three can take.
func lastDay(name, about string, burns ...float64) Scenario {
	start := time.Date(2026, 12, 22, 4, 20, 0, 0, time.UTC)
	sc := Scenario{Name: name, About: about, Start: start, Length: 24 * time.Hour, Burns: burns, Demand: Curve{}}
	for i, a := range []struct{ left, hours float64 }{{0.86, 10.7}, {0.57, 11.5}, {0.65, 13.4},
		{0.31, 56}, {0.50, 58}, {0.63, 58}, {0.59, 64}, {0.68, 69}, {0.71, 73}, {0.70, 74}, {0.84, 75}, {0.88, 75}, {0.89, 75}} {
		sc.Accounts = append(sc.Accounts, Account{ID: fmt.Sprintf("account-%02d", i+1), Provider: claude, Daemon: home, Meters: []Meter{
			{Name: WeekMeter, Size: 1, Used: 1 - a.left, Window: week, Rolls: start.Add(time.Duration(a.hours * float64(time.Hour))).Truncate(step)}}})
	}
	for range 24 {
		sc.Demand[Opus] = append(sc.Demand[Opus], 0.3)
	}
	return sc
}

// even is a pool of n accounts of each provider, three weeks of it, whose rolls
// are spread evenly over the week and which asks for use times what the
// accounts refill. What each has used is its share of the week gone by, at that
// use. With saved, each holds a reset that lapses on the fourth day. Size is a
// Claude account's; one below 1 is a Pro or Max 5x plan, which has five-hour
// windows.
func even(n int, size float64, name string, use float64, saved bool, start time.Time, shape Curve) Scenario {
	sc := Scenario{Name: fmt.Sprintf("%d %s", n, name), Start: start, Length: 3 * week}
	if saved {
		sc.Name += " +r"
	}
	sizes := map[accounts.Provider]float64{claude: size, codex: 1}
	for _, provider := range []accounts.Provider{claude, codex} {
		for i := range n {
			left := (float64(i) + 0.5) / float64(n)
			rolls := start.Add(time.Duration(left * float64(week))).Truncate(step)
			used := min(1, use) * (1 - left)
			a := Account{ID: fmt.Sprintf("%s-%02d", provider, i+1), Provider: provider, Daemon: home,
				Meters: []Meter{{Name: WeekMeter, Size: sizes[provider], Used: used * sizes[provider], Window: week, Rolls: rolls}}}
			kind, restarts := accounts.ResetKindClaudeWeek, false
			if provider == claude {
				a.Meters = append(a.Meters, Meter{Name: FableMeter, Model: Fable, Size: fableShare * size, Used: used * fableShare * size / 2, Window: week, Rolls: rolls})
			} else {
				kind, restarts = accounts.ResetKindCodexRateLimits, true
			}
			if provider == codex || size < 1 {
				a.Meters = append(a.Meters, fiveHourOf(provider, sizes[provider]))
			}
			if saved {
				a.hold(Reset{Kind: kind, Expires: start.Add(84 * time.Hour), restarts: restarts})
			}
			sc.Accounts = append(sc.Accounts, a)
			sc.past = append(sc.past, past{week: []float64{used}, fable: []float64{used / 2}})
		}
	}
	hours := len(shape[Opus])
	sc.Demand = shape.scaled(func(model string, _ int) float64 {
		return use * float64(n) * sizes[ProviderOf(model)] / shape.sum(model, hours)
	}).repeated(3)
	return sc
}

// ramp is the scenario with a full pool's week asked for in its first hours.
func (sc Scenario) ramp(name, about string, hours int) Scenario {
	size := map[accounts.Provider]float64{}
	for _, a := range sc.Accounts {
		size[a.Provider] += a.Week().Size
	}
	steady := sc.Demand
	sc.Name, sc.About = name, about
	sc.Demand = steady.scaled(func(model string, hour int) float64 {
		if hour >= hours {
			return 1
		}
		return size[ProviderOf(model)] / steady.sum(model, hours)
	})
	return sc
}
