package selectacct

import (
	"testing"
	"time"
)

// The drain predicates on a score that still carries a reserve inside a drain
// window -- the 24h window with PATCHES §60's release off here, or a reset
// holder's early burndown (TestEarlyBurndownKeepsTheHoldout) -- do not drain it
// into its holdout. Endgame drain will hand back an account at
// 1%, so a holdout enforced only in usableForNewSession would be eaten there.
func TestEndgameDrainDoesNotEatTheReserve(t *testing.T) {
	now := time.Now()
	inEndgame := now.Add(6 * time.Hour)

	reserved := Score{
		AccountID:      "main",
		Headroom:       1,
		ShortHeadroom:  1,
		WeeklyOnly:     true,
		WeeklyHeadroom: 0.04,
		Reserve:        0.05,
		WeeklyResetAt:  inEndgame,
	}
	if reserved.endgameDrainEligible(now) {
		t.Fatal("endgame drain claimed a reserved account inside its holdout")
	}
	if reserved.routableForNewSession(now, true) {
		t.Fatal("routableForNewSession admitted a reserved account via the endgame widening")
	}

	// Same account above its holdout still drains normally -- the reserve is a
	// floor, not an exemption from endgame.
	spendable := reserved
	spendable.WeeklyHeadroom = 0.40
	if !spendable.endgameDrainEligible(now) {
		t.Fatal("reserved account above its holdout was refused the endgame drain")
	}
}

// Fail open on missing telemetry: a zero WeeklyHeadroom on a non-exhausted
// score means the weekly window was never measured, not that the week is gone.
// Refusing there would turn a telemetry gap into an outage.
func TestReserveFailsOpenWhenWeeklyIsUnknown(t *testing.T) {
	score := Score{
		Headroom:       1,
		ShortHeadroom:  1,
		WeeklyOnly:     true,
		WeeklyHeadroom: 0,
		Reserve:        0.05,
	}
	if score.belowWeeklyReserve() {
		t.Fatal("unmeasured weekly budget read as inside the holdout")
	}
	if !score.usableForNewSession() {
		t.Fatal("account refused for lack of weekly telemetry; the reserve must fail open")
	}
}
