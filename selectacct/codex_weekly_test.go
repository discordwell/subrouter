package selectacct

import "testing"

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

// The forfeit bug. A Codex weekly window is a tumbling window: it starts on
// first use and then counts down to zero at 1s/s whether or not anyone spends
// (measured on seat-e8@example.com: used=0 throughout, reset 577390 ->
// 574981 over 37 minutes). So budget left on an OPENED account does not keep
// -- it expires. Refusing new sessions at 60% used forfeits the last 40% of
// every opened week, which is exactly the stranding usableForNewSession's own
// doc comment claims to have removed.
func TestCodexWeeklyGateIsAThinExhaustionFloor(t *testing.T) {
	for _, tc := range []struct {
		name       string
		used       float64
		wantUsable bool
	}{
		{"untouched week", 0, true},
		{"half spent", 50, true},
		// The old 0.40 cliff sat here. Both sides must now be usable: this
		// budget expires when the window rolls, so refusing it is a forfeit.
		{"just above the old floor", 60, true},
		{"just below the old floor", 61, true},
		{"deep into the week", 90, true},
		// The thin floor: a sliver left cannot sustain a new session.
		{"at the exhaustion floor", 96, false},
		{"fully spent", 100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			score := ScoreFromLimitWindows("codex", 0, codexWindows(tc.used, 300000))
			if got := score.usableForNewSession(); got != tc.wantUsable {
				t.Fatalf("usableForNewSession(%.0f%% used) = %v, want %v (headroom %.2f)",
					tc.used, got, tc.wantUsable, score.ShortHeadroom)
			}
		})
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
