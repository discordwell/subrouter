package poolsim

import (
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A pool that is never dry before its resets lapse can be full just after, and
// the model has it so whatever the demand is, but for what is spent on the weeks of
// the resets that were used in the last two days.
func TestThePoolIsFullWhenItsResetsLapse(t *testing.T) {
	for _, name := range []string{"live 1x", "live 1.5x", "live 2x", "live 3x"} {
		tally := play(t, named(t, name), NewBudget())[claude]
		if tally.AfterExpiry < 0.96 {
			t.Errorf("%s: the pool held %.0f%% just after the expiry", name, 100*tally.AfterExpiry)
		}
		if tally.ExpiredWorth > 0.1 {
			t.Errorf("%s: %d resets lapsed that would have added %.2f weeks", name, tally.Expired, tally.ExpiredWorth)
		}
	}
}

// 2026-12-22: three accounts rolled within 14 hours with 57 to 86% left. Counted
// by the burn of 2026-11, small sessions left 0.7 weeks there. A large one spends
// a thirtieth of a week an hour, so one draw in twelve leaves 0.12, and the mean
// of twelve is 0.01.
func TestTheLastDayIsSpentWhateverASessionBurns(t *testing.T) {
	const draws = 4
	for _, name := range []string{"last day small", "last day large", "last day mixed"} {
		lost, refused := 0.0, 0.0
		for seed := range uint64(draws) {
			sc := named(t, name)
			sc.Seed = seed
			tally := play(t, sc, NewBudget())[claude]
			lost, refused = lost+tally.Lost/draws, refused+tally.Refused/draws
		}
		if lost > 0.06 || refused > 0.01 {
			t.Errorf("%s: %.2f weeks were left at the rolls and %.2f refused", name, lost, refused)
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
