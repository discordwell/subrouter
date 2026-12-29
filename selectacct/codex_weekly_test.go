package selectacct

import (
	"testing"
	"time"
)

// The real production Codex window shape, as published by every account on
// both daemons on 2026-08-11. OpenAI removed the 5-hour bucket around
// 2026-07-12 (it was returned as `primary` before then, with the week as
// `secondary`); since then a Codex plan publishes ONE account-wide meter --
// `primary` at 604800s -- plus a per-model Spark pool, and no short window at
// all. Fixtures that model `primary` as 5h describe a shape upstream stopped
// sending, so every assertion built on them passes vacuously.
func codexWindows(usedPercent float64, resetAfterSeconds int64) []LimitWindow {
	return []LimitWindow{
		{Name: "primary", UsedPercent: usedPercent, LimitWindowSeconds: 604800, ResetAfterSeconds: resetAfterSeconds},
		{Name: "GPT-5.3-Codex-Spark/primary", Feature: "GPT-5.3-Codex-Spark", UsedPercent: 0, LimitWindowSeconds: 604800, ResetAfterSeconds: 604800},
	}
}

// What is left of a week that runs is lost when it rolls. So an account is spent to the last percent of its week (the owner,
// 2026-11-03), and the floor of five percent is about a five-hour window alone.
func TestAWeekIsSpentToItsLastPercent(t *testing.T) {
	for used, want := range map[float64]bool{0: true, 61: true, 99: true, 100: false} {
		scheduler := onBudget(ScoreFromLimitWindowsAt("codex", 0, codexWindows(used, 300000), time.Now()))
		if verdict := scheduler.NewSessionVerdict("", "codex", time.Now()); verdict.Eligible != want {
			t.Errorf("with %.0f%% of its week used: %+v, want eligible %v", used, verdict, want)
		}
	}
}
