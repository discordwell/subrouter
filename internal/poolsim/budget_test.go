package poolsim

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// withoutClaims is the model that lets every reset lapse.
type withoutClaims struct{ *Budget }

func (withoutClaims) Claim(*Pool, *Reading) bool { return false }

// Saved resets are used before they lapse, so that the pool is fuller just after
// than it would be without them, whatever the demand is.
func TestThePoolIsFullWhenItsResetsLapse(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: four made-up weeks of a large pool")
	}
	for _, name := range []string{"live 1x", "live 3x"} {
		sc := named(t, name)
		used, unused := play(t, sc, NewBudget())[claude], play(t, sc, withoutClaims{NewBudget()})[claude]
		if used.AfterExpiry <= unused.AfterExpiry || used.ExpiredWorth > unused.ExpiredWorth/10 {
			t.Errorf("%s: the pool held %.1f%% just after the expiry, and resets worth %.2f weeks lapsed; without claims %.1f%% and %.2f",
				name, 100*used.AfterExpiry, used.ExpiredWorth, 100*unused.AfterExpiry, unused.ExpiredWorth)
		}
	}
}

// 2026-12-22: three accounts rolled within 14 hours with 57 to 86% left. Counted
// by the burn of 2026-11, small sessions left 0.7 weeks there, a third of it.
func TestTheLastDayIsSpentWhateverASessionBurns(t *testing.T) {
	const draws = 4
	for _, name := range []string{"last day small", "last day large", "last day mixed"} {
		sc := named(t, name)
		left := play(t, sc, latest{})[claude].Lost // by a policy that looks at no roll
		wasted := 0.0
		for seed := range uint64(draws) {
			sc.Seed = seed
			tally := play(t, sc, NewBudget())[claude]
			wasted += (tally.Lost + tally.Refused) / draws
		}
		if wasted > left/10 {
			t.Errorf("%s: %.2f weeks were left at the rolls or refused, want far less than %.2f", name, wasted, left)
		}
	}
}

func TestNoGameBreaksTheBooks(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: sixty made-up weeks")
	}
	for _, sc := range Games(60, 3) {
		best := Best(sc)
		for provider, tally := range play(t, sc, NewBudget()) {
			if tally.Served > best[provider].Served+1e-6 {
				t.Errorf("%s (%s): %s served more than was possible", sc.Name, sc.About, provider)
			}
		}
	}
}

// The model decides the same behind the router's own gates, on whole-percent
// readings that can be stale. What a policy serves and still holds is within a
// tenth of a week of the model's alone, on average over the scenarios.
func TestTheRealSchedulerKeepsTheModelsResult(t *testing.T) {
	names := []string{"live 1x", "live 2x", "live 3x", "ramp", "early restart", "stale readings", "5 heavy +r", "mixed plans"}
	apart := map[accounts.Provider]float64{}
	for _, name := range names {
		sc := named(t, name)
		model, router := play(t, sc, NewBudget()), play(t, sc, NewRouter())
		for provider, m := range model {
			r := router[provider]
			by := m.Served + m.AtEnd - r.Served - r.AtEnd
			apart[provider] += by / float64(len(names))
			t.Logf("%s, %s: %+.2f weeks", name, provider, by)
		}
	}
	for provider, by := range apart {
		if by > 0.1 {
			t.Errorf("%s: the model in the router ends %.2f weeks short of the model", provider, by)
		}
	}
}

// withoutShares is the model that looks at the week alone for an Opus session.
type withoutShares struct{ *Budget }

func (w withoutShares) Observe(p *Pool) {
	w.Budget.Observe(p)
	w.scarce = nil
}

// The owner, 2026-12-25: "Ideally subrouter will Just Work because it's looking at
// Fable quotas and once that starts being a rate-limiting factor all the fable
// preservation code kicks in!" So more of Fable's work is served as Fable where it
// runs short, for no work of Opus and no budget, and nothing changes where it does not.
func TestFableIsSparedWhereItRunsShort(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: twenty-six made-up weeks")
	}
	const draws = 4
	for name, more := range map[string]float64{"fable half spent": 0.15, "fable from nothing": 0.2, "fable fades": 0} {
		sc, with, without := named(t, name), Tally{}, Tally{}
		for seed := range uint64(draws) {
			sc.Seed = seed
			for tally, policy := range map[*Tally]Policy{&with: NewBudget(), &without: withoutShares{NewBudget()}} {
				played := play(t, sc, policy)[claude]
				tally.Fable += played.Fable / draws
				tally.Served += played.Served / draws
				tally.AtEnd += played.AtEnd / draws
			}
		}
		t.Logf("%s: %.2f weeks of Fable instead of %.2f, and %.2f of Opus instead of %.2f", name, with.Fable, without.Fable, with.Served-with.Fable, without.Served-without.Fable)
		if with.Fable < without.Fable+more-0.01 {
			t.Errorf("%s: %.2f weeks of work were served in Fable, and %.2f without the rule; want %.2f more", name, with.Fable, without.Fable, more)
		}
		if opus, before := with.Served-with.Fable, without.Served-without.Fable; opus < before-0.03 || with.Served+with.AtEnd < without.Served+without.AtEnd-0.03 {
			t.Errorf("%s: %.2f weeks were served in Opus and %.2f are left; without the rule %.2f and %.2f", name, opus, with.AtEnd, before, without.AtEnd)
		}
	}
	sc := named(t, "live 1x")
	for h, fable := range sc.Demand[Fable] { // a tenth of the work of Claude
		all := fable + sc.Demand[Opus][h]
		sc.Demand[Fable][h], sc.Demand[Opus][h] = all/10, 9*all/10
	}
	if with, without := play(t, sc, NewBudget())[claude], play(t, sc, withoutShares{NewBudget()})[claude]; *with != *without {
		t.Errorf("Fable is hardly used, and yet the rule changes the week: %+v instead of %+v", *with, *without)
	}
}

// It begins within an hour or two of the first Fable, and ends within seven of the last.
func TestTheShareOfFableComesAndGoes(t *testing.T) {
	short := func(name string, hour int) float64 {
		sc, policy := named(t, name), NewBudget()
		r := newRun(sc, policy)
		for tick := range int(time.Duration(hour) * time.Hour / step) {
			if err := r.tick(tick); err != nil {
				t.Fatal(err)
			}
		}
		return policy.scarce[selectacct.ModelKey(Fable)]
	}
	for _, c := range []struct {
		name string
		hour int
		runs bool
	}{{"fable from nothing", 24, false}, {"fable from nothing", 27, true}, {"fable fades", 20, true}, {"fable fades", 35, false}} {
		if got := short(c.name, c.hour); (got > 0.5) != c.runs || !c.runs && got > 0 {
			t.Errorf("%s, hour %d: Fable runs short by %.2f; want it %v", c.name, c.hour, got, c.runs)
		}
	}
}
