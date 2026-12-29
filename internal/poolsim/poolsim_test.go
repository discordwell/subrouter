package poolsim

import (
	"testing"
	"time"
)

// These play weeks that have not happened with the ranking, the claims and the budget model of the daemon. Nothing in the net runs
// long enough to see a rule that looks right for a day and wastes a week.

func play(t *testing.T, name string, p Policy, seed uint64) *Tally {
	t.Helper()
	for _, sc := range Scenarios() {
		if sc.Name == name {
			sc.Seed = seed
			tallies, err := Play(sc, p)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return tallies[claude]
		}
	}
	t.Fatalf("no scenario named %q", name)
	return nil
}

// latest is a bad policy: it spends the budget that would keep longest, lets every other roll go by, and claims nothing.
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

// 2026-12-22: three accounts rolled within 14 hours with 57 to 86% left. The work fills such weeks whatever a session burns, and
// no saved reset lapses that could have been used.
func TestTheRouterWastesNoWeekAndNoReset(t *testing.T) {
	names := []string{"last day small", "last day large", "last day mixed"}
	if !testing.Short() { // four made-up weeks of a large pool
		names = append(names, "live 1x")
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bad, router := play(t, name, latest{}, 1), play(t, name, NewToday(), 1)
			if bad.Lost == 0 || router.Lost+router.Refused > bad.Lost/3 || router.ExpiredWorth > bad.ExpiredWorth/10 {
				t.Errorf("%.2f weeks were left at the rolls, %.2f refused, and resets worth %.2f lapsed; a policy that looks at no roll wastes %.2f and %.2f",
					router.Lost, router.Refused, router.ExpiredWorth, bad.Lost, bad.ExpiredWorth)
			}
		})
	}
}

// The owner, 2026-11-27 (PATCHES §110): an account that would waste its week takes work as soon as that shows, and not only in its
// last day.
func TestAnIdleFullAccountTwoDaysFromItsRollTakesTheWork(t *testing.T) {
	start := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	sc := Scenario{Name: "two idle accounts", Start: start, Length: 47 * time.Hour, Demand: Curve{Opus: make([]float64, 47)}}
	for i := range sc.Demand[Opus] {
		sc.Demand[Opus][i] = 0.02
	}
	for id, rolls := range map[string]time.Duration{"a": 48 * time.Hour, "b": 130 * time.Hour} {
		sc.Accounts = append(sc.Accounts, Account{ID: id, Provider: claude, Daemon: home, Meters: []Meter{{Name: WeekMeter, Size: 1, Window: week, Rolls: start.Add(rolls)}}})
	}
	r := newRun(sc, NewToday())
	for tick := range sc.ticks() {
		if err := r.tick(tick); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range r.accounts {
		if left := a.Week().Left(); a.ID == "a" && left > 0.2 || a.ID == "b" && left < 0.9 {
			t.Errorf("after two days of light work %.2f of %s's week is left; a's rolls in an hour and b's in three days", left, a.ID)
		}
	}
}

// fableForAll is the router without its care for Fable: an Opus chat goes by the week alone.
type fableForAll struct{ *Today }

func (f fableForAll) Observe(p *Pool) {
	f.Today.Observe(p)
	f.budget.scarce = nil
}

// The owner, 2026-12-25: "Ideally subrouter will Just Work because it's looking at Fable quotas and once that starts being a
// rate-limiting factor all the fable preservation code kicks in!" So more of Fable's work is served as Fable where it runs short,
// for no work of Opus and no budget.
func TestFableIsSparedWhereItRunsShort(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: sixteen made-up days of a large pool")
	}
	for _, name := range []string{"fable half spent", "fable from nothing"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			with, without := play(t, name, NewToday(), 1), play(t, name, fableForAll{NewToday()}, 1)
			if with.Fable < without.Fable+0.1 || with.Served-with.Fable < without.Served-without.Fable-0.03 || with.Served+with.AtEnd < without.Served+without.AtEnd-0.03 {
				t.Errorf("weeks served in Fable %.2f, in all %.2f, and left %.2f; without the rule %.2f, %.2f and %.2f",
					with.Fable, with.Served, with.AtEnd, without.Fable, without.Served, without.AtEnd)
			}
		})
	}
}

// The simulator's own check: a week that somebody invents or forgets ends the game.
func TestAPlantedErrorBreaksTheBooks(t *testing.T) {
	var sc Scenario
	for _, sc = range Scenarios() {
		if sc.Name == "live 2x" {
			break
		}
	}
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
