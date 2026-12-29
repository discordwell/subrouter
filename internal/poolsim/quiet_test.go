package poolsim

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// rules are what is compared: the order for home's own accounts, and how many sessions an
// account takes on its last day.
var rules = []struct {
	name string
	rule Rule
}{
	{"double", Rule{Double: true, Load: today}},
	{"none", Rule{Load: today}},
	{"2h", Rule{Ahead: 2, Load: today}},
	{"5h", Rule{Ahead: 5, Load: today}},
	{"12h", Rule{Ahead: 12, Load: today}},
	{"24h", Rule{Ahead: 24, Load: today}},
	{"measured 1 in 20", Rule{Quiet: 0.95, First: true, Load: today}},
	{"measured worst", Rule{Quiet: 1, First: true, Load: today}},
	{"double -expiry", Rule{Double: true, NoExpiry: true, Load: today}},
	{"none -expiry", Rule{NoExpiry: true, Load: today}},
	{"double +32", Rule{Double: true, Load: Load{Gated: true, LastDay: 32}}},
	{"double +64", Rule{Double: true, Load: Load{Gated: true, LastDay: 64}}},
	{"double +quiet", Rule{Double: true, Load: Load{Gated: true, LastDay: 64, Quiet: 0.95}}},
	{"none +64", Rule{Load: Load{Gated: true, LastDay: 64}}},
	{"none +quiet", Rule{Load: Load{Gated: true, LastDay: 64, Quiet: 0.95}}},
}

var today = Load{Gated: true}

// The router itself and the rule that is said to be the router's play the same run.
func TestTheDoubleRuleIsTheRouters(t *testing.T) {
	sc := pools(t, "live", 1, func(int) float64 { return 0.3 }, 0)
	sc.Length = 100 * time.Hour
	is, says := play(t, sc, NewToday()), play(t, sc, NewTodayBy(Rule{Double: true}))
	for provider := range is {
		a, b := *is[provider], *says[provider]
		a.AfterExpiry, b.AfterExpiry = 0, 0
		if a != b {
			t.Errorf("%s: %+v instead of %+v", provider, b, a)
		}
	}
}

// pools are the pools played: three weeks of the live one, with the demand of the last
// three on record, which come to load times what the last week asked for; the four weeks on
// record; and the live one with a fifth of the accounts at home.
func pools(t *testing.T, name string, load float64, share func(int) float64, off int) Scenario {
	const run, week1, all = 504, 168, 682
	name, kind, _ := strings.Cut(name, ", ")
	burn, longer := 0.0075, 1.0 // what the owner's sessions spent an hour on 2026-12-22
	switch kind {
	case "small":
		burn = 0.004
	case "long":
		longer = 5
	}
	if name == "recorded" {
		sc := named(t, "recorded")
		sc.Demand = sc.Demand.scaled(func(string, int) float64 { return load })
		sc.Burns, sc.Longer = []float64{burn}, longer
		return sc.shared(share, off, nil)
	}
	sc := named(t, "live 1x")
	sc.Burns, sc.Longer = []float64{burn}, longer
	last, whole := trace(-1-week1, week1), trace(-1-run, run)
	sc.Length, sc.Demand = run*time.Hour, whole.scaled(func(model string, _ int) float64 {
		return load * 3 * last.sum(model, week1) / whole.sum(model, run)
	})
	switch name {
	case "live 5 at home":
		for i := range sc.Accounts {
			if i%5 == 3 {
				sc.Accounts[i].Daemon = home
			}
		}
	case "live no resets":
		for i := range sc.Accounts {
			sc.Accounts[i].Resets = nil
		}
	}
	return sc.shared(func(h int) float64 { return share(h + all - run) }, off, trace(0, all-run))
}

// madeUp is home's share of the work by the hour: as steady as it was in the month to
// 2026-12-28, when home's own agents left out 17 hours of usual work on one day in 20 and
// all together 11.5, and half of the work was home's. Hours that are close are alike.
func madeUp(seed uint64) func(int) float64 {
	const before, all, spread, alike = 1000, 2000, 1.5, 0.9
	draw := rand.New(rand.NewPCG(seed, 77))
	at, shares := draw.NormFloat64(), make([]float64, all)
	for i := range shares {
		at = alike*at + math.Sqrt(1-alike*alike)*draw.NormFloat64()
		shares[i] = 1 / (1 + math.Exp(-spread*at))
	}
	return func(h int) float64 { return shares[h+before] }
}

// TestQuietTable plays what QUIET names, POOL|LOAD|CASE|STARTS|SEEDS with a semicolon
// between several, and writes a line for each run and provider to QUIET_OUT.
func TestQuietTable(t *testing.T) {
	plan := os.Getenv("QUIET")
	if plan == "" {
		t.Skip("QUIET is not set")
	}
	out, err := os.Create(os.Getenv("QUIET_OUT"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	only := os.Getenv("QUIET_RULES")
	var lock sync.Mutex
	var wait sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	fmt.Fprintln(out, "pool,load,case,start,seed,rule,provider,asked,refused,refused_home,lost,lost_home,at_end,end_home,moves,claims,given_back,expired_worth,fable,rebuilt,lost_then")
	for _, block := range strings.Split(plan, ";") {
		f := strings.Split(block, "|")
		pool, what := f[0], f[2]
		load, _ := strconv.ParseFloat(f[1], 64)
		seeds, _ := strconv.Atoi(f[4])
		for seed := range uint64(seeds) {
			off := map[string]int{"nights 8": 8, "nights 16": 16}[what]
			base := pools(t, pool, load, madeUp(seed), off)
			base.Seed = seed + 1
			for _, start := range starts(what, f[3]) {
				sc := base.struck(what, start)
				sc.Watch = Spell{start, start + 48} // a surprise and the day after it
				for _, r := range rules {
					if only != "" && !strings.Contains(","+only+",", ","+r.name+",") {
						continue
					}
					wait.Add(1)
					slots <- struct{}{}
					go func() {
						defer func() { <-slots; wait.Done() }()
						tallies, err := Play(sc, NewTodayBy(r.rule))
						if err != nil {
							t.Errorf("%s %s %s: %v", pool, what, r.name, err)
							return
						}
						lock.Lock()
						defer lock.Unlock()
						for provider, x := range tallies {
							fmt.Fprintf(out, "%q,%g,%s,%d,%d,\"%s\",%s,%.4f,%.4f,%.4f,%.4f,%.4f,%.4f,%.4f,%d,%d,%.4f,%.4f,%.4f,%.4f,%.4f\n", pool, load, what, start, seed, r.name, provider,
								x.Asked, x.Refused, x.RefusedHome, x.Lost, x.LostHome, x.AtEnd, x.EndHome, x.Moves, x.Claims, x.GivenBack, x.ExpiredWorth, x.Fable, x.Rebuilt, x.LostThen)
						}
					}()
				}
			}
		}
	}
	wait.Wait()
}

// struck is the scenario with a surprise at an hour: everybody gone, gone and back with
// what was left undone, or the laptop shut, for the hours that end the case's name.
func (sc Scenario) struck(what string, start int) Scenario {
	kind := strings.Fields(what)
	lasts := 0
	if len(kind) > 1 {
		lasts, _ = strconv.Atoi(kind[1])
	}
	switch kind[0] {
	case "gone", "expiry":
		return sc.gone(start, start+lasts)
	case "back":
		out := sc.gone(start, start+lasts)
		for _, c := range [][2]Curve{{sc.Demand, out.Demand}, {sc.Elsewhere, out.Elsewhere}} {
			for model, hours := range c[1] {
				for h := start; h < start+lasts && h+lasts < len(hours); h++ {
					hours[h+lasts] += c[0][model][h]
				}
			}
		}
		return out
	case "shut", "lapse":
		return sc.shut(start, start+lasts)
	}
	return sc
}

// starts are the hours at which a surprise comes: n of them, spread over the run and over
// the clock, or so many hours before the saved resets lapse.
func starts(what, n string) (out []int) {
	const lapse = 83 // the live Claude resets, from the start
	switch strings.Fields(what)[0] {
	case "expiry", "lapse":
		return []int{lapse - 23, lapse - 18, lapse - 12, lapse - 6, lapse - 2}
	case "gone", "back", "shut":
		count, _ := strconv.Atoi(n)
		for i := range count {
			out = append(out, 7+i*(504-90)/count+(i*5)%9)
		}
		return out
	}
	return []int{0}
}
