package selectacct

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

// These pin the merge of upstream's provider-scoped identity (ScoreKey-keyed
// session counts, codex-owner-<hash> account IDs) into this fork's scheduler,
// whose counts, live counts and reserves were bare-ID keyed. Each one fails
// silently in production -- a zero count or an absent holdout raises no error --
// so the only guard is a test that constructs the keying and reads it back.

func weeklyScore(provider account.Provider, id string, remaining float64) Score {
	return Score{
		AccountID: id, Provider: provider, Fresh: true, WeeklyOnly: true,
		Headroom: remaining, ShortHeadroom: remaining,
		WeeklyHeadroom: remaining, WeeklyRemaining: remaining,
		WeeklyResetAt: time.Now().Add(48 * time.Hour),
	}
}

// Builders are copy-then-modify: a literal-built scheduler silently dropped
// reserves, which released the holdout on every failover pick.
func TestBuildersKeepTheHoldoutWhateverTheOrder(t *testing.T) {
	score := weeklyScore(account.ProviderClaude, "held", 0.1)
	score.ModelScores = map[string]Score{"claudeopus": weeklyScore(account.ProviderClaude, "held", 0.1)}
	reserves := map[string]float64{"held": 0.2}
	chains := map[string]Scheduler{
		"reserves then ForModel":      NewScheduler([]Score{score}).WithReserves(reserves).ForModel("claude-opus"),
		"reserves then session count": NewScheduler([]Score{score}).ForModel("claude-opus").WithReserves(reserves).WithSessionCounts(map[string]int{"held": 1}),
		"reserves then overlay":       applyExhaustionMarks(NewScheduler([]Score{score}).WithReserves(reserves), map[string]time.Time{poolScopedExhaustionKey(account.ProviderClaude, "other", ""): time.Now().Add(time.Hour)}, time.Now()),
	}
	for name, scheduler := range chains {
		if !scheduler.InHoldout(account.ProviderClaude, "held") {
			t.Errorf("%s: holdout lost", name)
		}
	}
}

// In this fork WeeklyHeadroom 0 means "weekly unmeasured" and fails open.
// Upstream's paid-fallback field of the same name defaulted to 1; no default
// of 1 may land on ours, or an unmeasured account reads as a full budget.
func TestNoPathDefaultsWeeklyHeadroomToOne(t *testing.T) {
	shortOnly := ScoreFromLimitWindowsAt("a", 0, []LimitWindow{
		{Name: "5h", UsedPercent: 10, LimitWindowSeconds: 5 * 60 * 60, ResetAfterSeconds: 3600},
	}, time.Now())
	if shortOnly.WeeklyHeadroom != 0 || shortOnly.WeeklyRemaining != 0 {
		t.Fatalf("no weekly window, yet weekly = %v/%v", shortOnly.WeeklyHeadroom, shortOnly.WeeklyRemaining)
	}
	if got := NewScheduler(nil).ScoreFor(account.ProviderClaude, "ghost").WeeklyHeadroom; got != 0 {
		t.Fatalf("optimistic default WeeklyHeadroom = %v, want 0 (unmeasured)", got)
	}
	ref := NewSchedulerRef(NewScheduler(nil))
	ref.MarkExhaustedUntil(account.ProviderClaude, "unscored", "", time.Now().Add(time.Hour))
	ref.MarkExhaustedUntil(account.ProviderClaude, "unscored-pool", "claude-opus", time.Now().Add(time.Hour))
	for _, id := range []string{"unscored", "unscored-pool"} {
		if got := ref.Get().ScoreFor(account.ProviderClaude, id).WeeklyHeadroom; got != 0 {
			t.Fatalf("%s: exhaustion overlay invented WeeklyHeadroom = %v", id, got)
		}
	}
}
