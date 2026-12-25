package selectacct

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

// PATCHES §60: an owner's holdout is lifted in the last day before the
// account's weekly roll, which would otherwise wipe it unspent.

func TestTheHoldoutIsLiftedInTheLastDay(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		rolls time.Duration
		want  string
	}{{25 * time.Hour, VerdictHoldout}, {23 * time.Hour, VerdictEligible}} {
		s := onBudget(Score{AccountID: "main", Provider: account.ProviderClaude, Fresh: true, Headroom: 0.04, ShortHeadroom: 0.9,
			WeeklyHeadroom: 0.04, WeeklyRemaining: 0.04, WeeklyResetAt: now.Add(c.rolls)}).WithReserves(map[string]float64{"main": 0.05})
		if v := s.NewSessionVerdict(account.ProviderClaude, "main", now); v.Reason != c.want {
			t.Errorf("4%% of a week left, 5%% kept, and it rolls in %s: %+v, want %s", c.rolls, v, c.want)
		}
	}
}

// A model pool can carry a meter with its own reset (Fable). The holdout is a
// fraction of the ACCOUNT's week, so in that pool's view too the release
// follows the account's roll (PATCHES §60).
func TestFinalDayReleaseFollowsTheAccountsRollInAModelPool(t *testing.T) {
	const tonight, later = 10 * time.Hour, 72 * time.Hour
	for _, roll := range []struct{ account, pool time.Duration }{{later, tonight}, {tonight, later}} {
		now := time.Now()
		main := Score{AccountID: "main", Provider: account.ProviderClaude, Fresh: true,
			Headroom: 0.04, ShortHeadroom: 0.9, WeeklyHeadroom: 0.04, WeeklyRemaining: 0.04, WeeklyResetAt: now.Add(roll.account)}
		pool := main
		pool.WeeklyResetAt = now.Add(roll.pool)
		main.ModelScores = map[string]Score{ModelKey("claude-fable"): pool}
		view := NewScheduler([]Score{main}).WithReserves(map[string]float64{"main": 0.05}).ForModel("claude-fable")
		if held := view.InHoldout(account.ProviderClaude, "main"); held != (roll.account == later) {
			t.Errorf("the account rolls in %s and its Fable meter in %s: held %v", roll.account, roll.pool, held)
		}
	}
}
