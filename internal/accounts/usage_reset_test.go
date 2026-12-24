package accounts

import (
	"testing"
	"time"
)

func TestResetTimePrefersResetAt(t *testing.T) {
	reset := time.Date(2026, 9, 28, 3, 19, 0, 0, time.UTC)
	window := UsageWindow{ResetAfterSeconds: 9999, ResetAt: reset}
	if got := window.ResetTime(reset.Add(-time.Hour)); !got.Equal(reset) {
		t.Fatalf("ResetTime = %v, want %v", got, reset)
	}
	windows := []UsageWindow{window}
	got := ResetsAsOf(windows, reset.Add(-2*time.Minute))
	if got[0].ResetAfterSeconds != 120 || windows[0].ResetAfterSeconds != 9999 {
		t.Fatalf("ResetsAsOf = %d (input %d), want 120 without mutating input", got[0].ResetAfterSeconds, windows[0].ResetAfterSeconds)
	}
	if got := ResetsAsOf(windows, reset.Add(time.Minute))[0].ResetAfterSeconds; got != 0 {
		t.Fatalf("past reset = %d, want 0", got)
	}
}
