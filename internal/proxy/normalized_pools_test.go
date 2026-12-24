package proxy

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/selectacct"
)

// The scheduler scores every quota pool separately and then routes with
// ForModel. Publishing only the collapsed top-level score left every consumer
// unable to answer the question routing answers internally: "can this account
// serve OPUS", which differs from "can it serve fable" whenever the two meters
// diverge.
//
// The windows below are the real shape a Claude account reports, taken from a
// live account on 2026-08-16: a completely full 5h window, a weekly window at
// 100%, and a fable pool that is separately nearly spent.
func claudeWindows(weeklyUsed, fableUsed, opusUsed float64) []selectacct.LimitWindow {
	return []selectacct.LimitWindow{
		{Name: "5h", UsedPercent: 0, LimitWindowSeconds: 18000, ResetAfterSeconds: 17667},
		{Name: "7d", UsedPercent: weeklyUsed, LimitWindowSeconds: 604800, ResetAfterSeconds: 8667},
		{Name: "opus-weekly", UsedPercent: opusUsed, LimitWindowSeconds: 604800,
			ResetAfterSeconds: 8667, Feature: "claude-opus"},
		{Name: "oauth-apps-weekly", UsedPercent: fableUsed, LimitWindowSeconds: 604800,
			ResetAfterSeconds: 8667, Feature: "claude-fable"},
	}
}

// setFableReservationForTest flips PATCHES §57's process switch for one test.
// Only for tests that are not t.Parallel. Scores are computed when they are
// built, so call it first.
func setFableReservationForTest(t *testing.T, on bool) {
	t.Helper()
	prev := selectacct.FableReservation()
	selectacct.SetFableReservation(on)
	t.Cleanup(func() { selectacct.SetFableReservation(prev) })
}

// And the reverse direction, which is the case that was misread twice: the
// top-level weekly_headroom is NOT the raw weekly remaining. With the Fable
// reservation on (SUBROUTER_FABLE_RESERVATION=1, PATCHES §57; off by default)
// it is net of that reservation, so the two legitimately differ and a consumer
// needs both.
func TestWeeklyHeadroomIsNotRawWeeklyRemaining(t *testing.T) {
	setFableReservationForTest(t, true)
	now := time.Now()
	// 25% of the week left, fable largely unspent -> a large reservation.
	score := selectacct.ScoreFromLimitWindowsAt("acct", 0, claudeWindows(75, 20, 0), now)
	normalized := normalizedFromScore(score, now)

	if normalized.Headroom <= normalized.WeeklyHeadroom {
		t.Fatalf("headroom %.3f should exceed weekly_headroom %.3f when fable is unspent: the "+
			"reservation is what separates them, and if they are equal the distinction this "+
			"publishes is untestable", normalized.Headroom, normalized.WeeklyHeadroom)
	}
}
