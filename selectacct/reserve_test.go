package selectacct

import "testing"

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
