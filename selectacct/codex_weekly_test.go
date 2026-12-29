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

// The shape contract itself. If upstream ever restores a 5h bucket this test
// is where the change surfaces, instead of silently re-arming the burn-rate
// gate underneath a scheduler tuned for a weekly-only meter.
func TestCodexPublishesNoShortWindow(t *testing.T) {
	for _, window := range codexWindows(10, 500000) {
		if isShortWindow(window) {
			t.Fatalf("window %q (%ds) classified short; codex has published weekly-only since 2026-07-12",
				window.Name, window.LimitWindowSeconds)
		}
	}
	score := ScoreFromLimitWindows("codex", 0, codexWindows(10, 500000))
	if score.ShortWindowSeconds != 0 {
		t.Fatalf("ShortWindowSeconds = %d, want 0 (no short window exists)", score.ShortWindowSeconds)
	}
	if score.WeeklyHeadroom <= 0 {
		t.Fatal("weekly headroom unset; the weekly meter is the only one codex has")
	}
}

// What is left of a week that runs is lost when it rolls. So an account is spent to the last percent of its week (the owner,
// 2026-11-03), and the floor of five percent is about a five-hour window alone.
func TestAWeekIsSpentToItsLastPercent(t *testing.T) {
	for used, want := range map[float64]bool{0: true, 61: true, 99: true, 100: false} {
		scheduler := onBudget(ScoreFromLimitWindows("codex", 0, codexWindows(used, 300000)))
		if verdict := scheduler.NewSessionVerdict("", "codex", time.Now()); verdict.Eligible != want {
			t.Errorf("with %.0f%% of its week used: %+v, want eligible %v", used, verdict, want)
		}
	}
}

// spreadAdjusted must ride on live concurrency, not on the lifetime session
// ledger. ~/.subrouter/sessions.json is never pruned -- activeSessionCountsByAccount says
// so in as many words -- and measured counts today span 1..45, which turns a
// "±13% nudge" into a 6.7x multiplier swing (0.870 vs 0.129) driven by
// eight-day-old history rather than by anything the account is doing now.
func TestSpreadAdjustedRidesOnLiveConcurrencyNotLifetimeSessions(t *testing.T) {
	const value = 1.0

	busyLifetime := Score{Sessions: 45}
	freshLifetime := Score{Sessions: 1}
	if busyLifetime.spreadAdjusted(value) != freshLifetime.spreadAdjusted(value) {
		t.Fatalf("lifetime sessions changed the ranking value (45 -> %.4f, 1 -> %.4f); "+
			"the ledger is never pruned, so this penalises history rather than load",
			busyLifetime.spreadAdjusted(value), freshLifetime.spreadAdjusted(value))
	}

	// Live concurrency still influences, and still only influences: at the
	// realistic ceiling it must not be able to override a 2x capacity gap.
	idle := Score{LiveSessions: 0}
	loaded := Score{LiveSessions: 3}
	if loaded.spreadAdjusted(value) >= idle.spreadAdjusted(value) {
		t.Fatal("live concurrency did not discount the ranking value")
	}
	if got := idle.spreadAdjusted(value) / loaded.spreadAdjusted(value); got > 2 {
		t.Fatalf("live-session discount spans %.2fx at 3 concurrent sessions; "+
			"sessions must influence the pick, not decide it", got)
	}
}
