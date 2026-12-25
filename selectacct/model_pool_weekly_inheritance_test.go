package selectacct

import (
	"testing"

	"github.com/discordwell/subrouter/account"
)

// Production publishes per-model weekly windows with NO reset time. Every live
// Claude account on the box read `opus-weekly … reset_seconds=0` while its
// account-wide `7d` window carried a real one.
//
// claudePoolWindows does not build that shape -- it stamps the account's
// weeklyResetSeconds onto every feature window. These fixtures reproduce the
// published shape instead of the convenient one.

// modelWindowsWithoutWeeklyReset mirrors what the provider actually returns:
// account-wide 5h/7d windows with real timing, and feature weeklies with
// ResetAfterSeconds ZERO.
func modelWindowsWithoutWeeklyReset(weeklyUsedPct, shortUsedPct float64, weeklyResetSeconds, shortResetSeconds int64) []LimitWindow {
	const (
		fiveHour = int64(5 * 60 * 60)
		sevenDay = int64(7 * 24 * 60 * 60)
	)
	windows := []LimitWindow{
		{Name: "5h", UsedPercent: shortUsedPct, LimitWindowSeconds: fiveHour, ResetAfterSeconds: shortResetSeconds},
		{Name: "7d", UsedPercent: weeklyUsedPct, LimitWindowSeconds: sevenDay, ResetAfterSeconds: weeklyResetSeconds},
	}
	for _, f := range []struct{ name, feature string }{
		{"opus-weekly", "claude-opus"},
		{"sonnet-weekly", "claude-sonnet"},
	} {
		// The feature weekly itself: reported, unused, and WITHOUT a reset.
		windows = append(windows, LimitWindow{
			Name: f.name, UsedPercent: 0, LimitWindowSeconds: sevenDay,
			ResetAfterSeconds: 0, Feature: f.feature,
		})
		// The 5h copy inside the pool keeps its real timing, exactly as the
		// live payload does -- which is what made the 5h window the only
		// surviving signal.
		windows = append(windows, LimitWindow{
			Name: "5h", UsedPercent: shortUsedPct, LimitWindowSeconds: fiveHour,
			ResetAfterSeconds: shortResetSeconds, Feature: f.feature,
		})
	}
	return windows
}

// Scoping must not take the week off an account.
func TestModelScopingKeepsTheWeek(t *testing.T) {
	score := claudeScore("acct", modelWindowsWithoutWeeklyReset(28.3, 0, 48973, 8772))
	scheduler := NewScheduler([]Score{score}).ForModel("claude-opus")

	scoped, ok := scheduler.LookupScore(account.ProviderClaude, "acct")
	if !ok {
		t.Fatal("scoped score missing entirely")
	}
	if scoped.WeeklyResetAt.IsZero() {
		t.Fatal("model-scoped score has a ZERO WeeklyResetAt")
	}
	if scoped.WeeklyHeadroom <= 0 {
		t.Fatalf("model-scoped WeeklyHeadroom = %v, want the account's weekly budget carried through",
			scoped.WeeklyHeadroom)
	}
}

// Remote is an account-level fact. A model sub-score that drops it silently
// relocates a peer into the local pool.
func TestModelScopingKeepsRemoteFlag(t *testing.T) {
	score := claudeScore("peer", modelWindowsWithoutWeeklyReset(28.3, 0, 48973, 8772))
	score.Remote = true
	scheduler := NewScheduler([]Score{score}).ForModel("claude-opus")

	scoped, ok := scheduler.LookupScore(account.ProviderClaude, "peer")
	if !ok {
		t.Fatal("scoped score missing")
	}
	if !scoped.Remote {
		t.Fatal("model scoping cleared Remote: a peer account now ranks as local")
	}
}
