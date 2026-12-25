package poolsim

import (
	"math"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

func named(t *testing.T, name string) Scenario {
	t.Helper()
	for _, sc := range Scenarios() {
		if sc.Name == name {
			return sc
		}
	}
	t.Fatalf("no scenario named %q", name)
	return Scenario{}
}

func play(t *testing.T, sc Scenario, p Policy) map[accounts.Provider]*Tally {
	t.Helper()
	tallies, err := Play(sc, p)
	if err != nil {
		t.Fatalf("%s: %v", sc.Name, err)
	}
	return tallies
}

// latest is a bad policy: it spends the budget that would keep longest, lets
// every other roll go by, and claims nothing.
type latest struct{}

func (latest) Place(p *Pool, model string) string {
	id, rolls := "", time.Time{}
	for _, a := range p.Accounts {
		if a.Provider == ProviderOf(model) && !a.Down && a.Room(model, p.Now) > 0 && a.Week().Rolls.After(rolls) {
			id, rolls = a.ID, a.Week().Rolls
		}
	}
	return id
}

func (latest) Claim(*Pool, *Reading) bool { return false }

func TestABadPolicyScoresWorse(t *testing.T) {
	sc := named(t, "live 3x")
	bad, today := play(t, sc, latest{})[claude], play(t, sc, NewToday())[claude]
	if bad.Lost <= today.Lost || bad.Expired <= today.Expired {
		t.Errorf("the bad policy lost %.1f weeks at rolls and let %d resets lapse, today's %.1f and %d",
			bad.Lost, bad.Expired, today.Lost, today.Expired)
	}
}

// The owner, 2026-11-27 (PATCHES §110): an account that would waste its week takes
// work as soon as that shows, and not only in its last day.
func TestAnIdleFullAccountTwoDaysFromItsRollTakesTheWork(t *testing.T) {
	sc := small(2, 1, 130)
	for i := range sc.Accounts[0].Meters {
		sc.Accounts[0].Meters[i].Rolls = sc.Start.Add(48 * time.Hour)
	}
	sc.Length, sc.Demand = 47*time.Hour, Curve{Opus: repeat(0.02, 47)}
	for name, c := range map[string]struct {
		policy Policy
		first  bool
	}{"today": {NewToday(), true}, "a policy that takes the latest roll": {latest{}, false}} {
		r := newRun(sc, c.policy)
		for tick := range sc.ticks() {
			if err := r.tick(tick); err != nil {
				t.Fatal(err)
			}
		}
		if left, other := r.accounts[0].Week().Left(), r.accounts[1].Week().Left(); (left < 0.2 && other > 0.9) != c.first {
			t.Errorf("%s: after two days of light work %.2f of the idle week is left, and %.2f of the one that rolls later", name, left, other)
		}
	}
}

func TestAPlantedErrorBreaksTheBooks(t *testing.T) {
	sc := named(t, "live 2x")
	for name, plant := range map[string]func(*run){
		"none":                     func(*run) {},
		"budget appears":           func(r *run) { r.accounts[0].Week().Used -= 0.01 },
		"a session is not charged": func(r *run) { r.books[claude].Served += 0.01 },
		"a claim is not booked":    func(r *run) { r.accounts[4].claim(r.now) },
		"demand is dropped":        func(r *run) { r.books[codex].Asked += 0.01 },
	} {
		r := newRun(sc, latest{})
		for tick := range sc.ticks() {
			if err := r.tick(tick); err != nil {
				t.Fatal(err)
			}
			if tick == 100 {
				plant(r)
			}
		}
		if _, err := r.close(); (err != nil) != (name != "none") {
			t.Errorf("%s: the check answered %v", name, err)
		}
	}
}

// small is n Claude accounts with left of their week, rolling after rolls
// hours, and more demand than they can meet for a week.
func small(n int, left float64, rolls int) Scenario {
	start := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	sc := Scenario{Name: "small", Start: start, Length: week, Demand: Curve{Opus: repeat(1, 168)}}
	for i := range n {
		sc.Accounts = append(sc.Accounts, Account{ID: string(rune('a' + i)), Provider: claude, Daemon: home, Meters: []Meter{
			{Name: WeekMeter, Size: 1, Used: 1 - left, Window: week, Rolls: start.Add(time.Duration(rolls) * time.Hour)},
			{Name: FableMeter, Model: Fable, Size: fableShare, Window: week, Rolls: start.Add(time.Duration(rolls) * time.Hour)}}})
	}
	return sc
}

func repeat(v float64, n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func TestBestAgainstPoolsWorkedOutByHand(t *testing.T) {
	hold := func(sc Scenario, kind accounts.ResetKind, hours int, restarts bool) Scenario {
		sc.Accounts[0].Resets = []Reset{{Kind: kind, Expires: sc.Start.Add(time.Duration(hours) * time.Hour), restarts: restarts}}
		return sc
	}
	from := func(sc Scenario, hours int) Scenario {
		sc.Demand = Curve{Opus: append(repeat(0, hours), repeat(1, 168-hours)...)}
		return sc
	}
	fable := func(sc Scenario) Scenario {
		sc.Demand = Curve{Fable: sc.Demand[Opus]}
		return sc
	}
	const weekReset, fableReset = accounts.ResetKindClaudeWeek, accounts.ResetKindClaudeFable
	for _, c := range []struct {
		name string
		sc   Scenario
		want float64
	}{
		{"what is left, then the week after the roll", small(1, 0.5, 100), 0.5 + 1},
		{"a reset adds a week", hold(small(1, 0.5, 100), weekReset, 50, false), 0.5 + 1 + 1},
		{"with no work before a reset lapses it adds what was used", hold(from(small(1, 0.5, 100), 60), weekReset, 50, false), 1 + 1},
		{"with no work before the roll only the new week counts", from(small(1, 0.5, 100), 110), 1},
		{"a claim that starts a new week takes the roll's place", hold(small(1, 0.5, 100), weekReset, 90, true), 0.5 + 1},
		{"unless it comes after the roll", hold(small(1, 0.5, 100), weekReset, 120, true), 0.5 + 1 + 1},
		{"Fable stops at its own meter", fable(small(1, 1, 100)), 0.5 + 0.5},
		{"a Fable reset gives back half a week", hold(fable(small(1, 1, 100)), fableReset, 50, false), 0.5 + 0.5 + 0.5},
		{"Fable work gains nothing from a reset that has lapsed", hold(fable(from(small(1, 1, 100), 130)), weekReset, 120, false), 0.5},
	} {
		if got := Best(c.sc)[claude].Served; math.Abs(got-c.want) > 1e-6 {
			t.Errorf("%s: %.6f weeks, want %.6f", c.name, got, c.want)
		}
	}
}

func TestWhatAClaimGivesBack(t *testing.T) {
	now := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	rolls := now.Add(50 * time.Hour)
	for _, c := range []struct {
		reset             Reset
		back, week, fable float64
		rolls             time.Time
	}{
		{Reset{Kind: accounts.ResetKindClaudeWeek}, 0.9, 0, 0, rolls},
		{Reset{Kind: accounts.ResetKindClaudeFable}, 0.4, 0.5, 0, rolls},
		{Reset{Kind: accounts.ResetKindCodexRateLimits, restarts: true}, 0.9, 0, 0, now.Add(week)},
	} {
		a := Account{Resets: []Reset{c.reset}, Meters: []Meter{
			{Name: WeekMeter, Size: 1, Used: 0.9, Window: week, Rolls: rolls},
			{Name: FableMeter, Model: Fable, Size: fableShare, Used: 0.4, Window: week, Rolls: rolls}}}
		back := a.claim(now)
		if math.Abs(back-c.back) > dust || math.Abs(a.Week().Used-c.week) > dust || a.Meter(FableMeter).Used != c.fable || !a.Week().Rolls.Equal(c.rolls) || len(a.Resets) != 0 {
			t.Errorf("a %s reset gave back %.2f and left %+v", c.reset.Kind, back, a)
		}
	}
}
