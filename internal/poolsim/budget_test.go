package poolsim

import (
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// withoutClaims is the model that lets every reset lapse.
type withoutClaims struct{ *Budget }

func (withoutClaims) Claim(*Pool, *Reading) bool { return false }

// Saved resets are used before they lapse, so that the pool is fuller just after
// than it would be without them, whatever the demand is.
func TestThePoolIsFullWhenItsResetsLapse(t *testing.T) {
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
