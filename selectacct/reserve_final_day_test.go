package selectacct

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

// PATCHES §60: an owner's holdout is lifted in the last day before the
// account's weekly roll, which would otherwise wipe it unspent.

// keepReserveThroughRollForTest turns §60's release off for the rest of the
// test and restores it in t.Cleanup. Only for tests that are not t.Parallel.
func keepReserveThroughRollForTest(t *testing.T) {
	t.Helper()
	prev := ReleaseReserveFinalDay()
	SetReleaseReserveFinalDay(false)
	t.Cleanup(func() { SetReleaseReserveFinalDay(prev) })
}

// atItsHoldout is main as the owner found it on 2026-10-29: 4% of its week
// left against a 5% holdout, with every other account spent.
func atItsHoldout(untilRoll time.Duration) Scheduler {
	return NewScheduler([]Score{
		{AccountID: "spent", Provider: account.ProviderClaude, Fresh: true,
			Headroom: 0, ShortHeadroom: 0, WeeklyHeadroom: 0, WeeklyResetAt: time.Now().Add(100 * time.Hour)},
		{AccountID: "main", Provider: account.ProviderClaude, Fresh: true,
			Headroom: 0.04, ShortHeadroom: 0.9, WeeklyHeadroom: 0.04, WeeklyRemaining: 0.04,
			WeeklyResetAt: time.Now().Add(untilRoll)},
	}).WithReserves(map[string]float64{"main": 0.05})
}

// The kill switch restores the holdout through the roll.
func TestHoldoutKeptThroughTheRollWithTheReleaseOff(t *testing.T) {
	keepReserveThroughRollForTest(t)
	now := time.Now()
	sched := atItsHoldout(5 * time.Hour)
	if !sched.InHoldout(account.ProviderClaude, "main") {
		t.Fatal("release off: an account 5h from its roll was not held in its holdout")
	}
	if v := sched.NewSessionVerdict(account.ProviderClaude, "main", now); v.Eligible {
		t.Fatalf("release off: verdict 5h from the roll = %+v, want refused", v)
	}
}

// The drain's taper is sized on the whole week once the holdout is lifted:
// 15 points above a 5% holdout allowed 3 sessions, and 20% unreserved allows 4.
// TestReservedDrainingAccountSpillsBeforeItsHoldout is the same pick with the
// release off.
func TestFinalDayDrainSizesOnTheWholeWeek(t *testing.T) {
	now := time.Now()
	owner := Score{
		AccountID: "owner", Provider: account.ProviderClaude,
		Headroom: 1, ShortHeadroom: 1, Fresh: true,
		WeeklyHeadroom: 0.20, WeeklyRemaining: 0.20, WeeklyResetAt: now.Add(10 * time.Hour),
	}
	healthy := claudeScore("healthy", claudePoolWindows(20, 20, 5, fourDays, twoHours))
	base := NewScheduler([]Score{owner, healthy}).WithReserves(map[string]float64{"owner": 0.05})
	if got := pickID(t, base.WithLiveSessionCounts(map[string]int{"owner": 3}), "owner", "healthy"); got != "owner" {
		t.Fatalf("pick with the owner carrying 3 = %q, want the owner still draining on its whole week", got)
	}
	if got := pickID(t, base.WithLiveSessionCounts(map[string]int{"owner": 4}), "owner", "healthy"); got != "healthy" {
		t.Fatalf("pick with the owner carrying 4 = %q, want the spill at the ladder's ceiling", got)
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

// A reset holder's early burndown (PATCHES §56) can start days before the
// roll. Outside the last day the holdout stands there: no burndown into it.
func TestEarlyBurndownKeepsTheHoldout(t *testing.T) {
	now := time.Now()
	sched := NewScheduler([]Score{{
		AccountID: "main", Provider: account.ProviderClaude, Fresh: true,
		Headroom: 0.04, ShortHeadroom: 0.9, WeeklyHeadroom: 0.04, WeeklyRemaining: 0.04,
		WeeklyResetAt: now.Add(72 * time.Hour), ResetHeldUntil: now.Add(48 * time.Hour),
	}}).WithReserves(map[string]float64{"main": 0.05})
	if !sched.ScoreFor(account.ProviderClaude, "main").HoldsReset(now) {
		t.Fatal("calibration: the fixture holds no reset, so early burndown never runs")
	}
	if !sched.InHoldout(account.ProviderClaude, "main") {
		t.Fatal("a reset holder 72h from its roll was not held in its holdout")
	}
	if v := sched.NewSessionVerdict(account.ProviderClaude, "main", now); v.Eligible || v.Burndown || v.Reason != VerdictHoldout {
		t.Fatalf("verdict = %+v, want refused for the holdout, not burning down", v)
	}
}
