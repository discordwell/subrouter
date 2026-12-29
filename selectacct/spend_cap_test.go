package selectacct

import (
	"testing"
	"time"
)

// spendCapWindows is a usage-based Codex seat as the proxy scores it
// (PATCHES.md §42): rate_limit is null, and the one meter is the workspace
// spend cap, published as an account-wide window with a nominal 30-day length.
func spendCapWindows(usedPercent float64, resetAfterSeconds int64) []LimitWindow {
	return []LimitWindow{{Name: "spend", UsedPercent: usedPercent, LimitWindowSeconds: 30 * 24 * 60 * 60, ResetAfterSeconds: resetAfterSeconds, SpendCap: true}}
}

// A spend cap is long, but it is billed: what is left of it at reset_at is
// money not spent, not budget forfeited at a roll. So it gates the seat on its
// real headroom and is no week. The
// budget model ranks such a seat after every plan (budget.Billed).
func TestSpendCapGatesAndIsNoWeek(t *testing.T) {
	now := time.Now()
	billed := ScoreFromLimitWindowsAt("billed", 0, spendCapWindows(50, 12*60*60), now)

	if billed.Headroom != 0.5 || billed.ShortHeadroom != 0.5 {
		t.Fatalf("Headroom/ShortHeadroom = %.2f/%.2f, want 0.50/0.50 from the cap", billed.Headroom, billed.ShortHeadroom)
	}
	if !billed.WeeklyOnly {
		t.Fatal("a seat whose only meter is its spend cap has no short window; it must read WeeklyOnly")
	}
	if !billed.WeeklyResetAt.IsZero() {
		t.Fatalf("a spend cap reads as a week that rolls at %v", billed.WeeklyResetAt)
	}
	if verdict := NewScheduler([]Score{billed}).NewSessionVerdict("", "billed", now); !verdict.Eligible {
		t.Fatalf("published verdict = %+v, want eligible (a peer reads this)", verdict)
	}

	if spent := ScoreFromLimitWindowsAt("spent", 0, spendCapWindows(100, 12*60*60), now); !spent.exhausted() {
		t.Fatalf("a cap at 100%% is not exhausted: %+v", spent)
	}

}
