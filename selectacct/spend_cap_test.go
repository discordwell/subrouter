package selectacct

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

// spendCapWindows is a usage-based Codex seat as the proxy scores it
// (PATCHES.md §42): rate_limit is null, and the one meter is the workspace
// spend cap, published as an account-wide window with a nominal 30-day length.
func spendCapWindows(usedPercent float64, resetAfterSeconds int64) []LimitWindow {
	return []LimitWindow{{Name: "spend", UsedPercent: usedPercent, LimitWindowSeconds: 30 * 24 * 60 * 60, ResetAfterSeconds: resetAfterSeconds, SpendCap: true}}
}

// A spend cap is long, but it is billed: what is left of it at reset_at is
// money not spent, not budget forfeited at a roll. So it gates the seat on its
// real headroom -- the floor and exhaustion still apply -- and is no week. The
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
	if !billed.usableForNewSession() {
		t.Fatal("a half-spent cap must still take new sessions")
	}
	if verdict := NewScheduler([]Score{billed}).NewSessionVerdict("", "billed", now); !verdict.Eligible {
		t.Fatalf("published verdict = %+v, want eligible (a peer reads this)", verdict)
	}

	// Gated on real headroom: the floor and exhaustion still hold.
	if nearly := ScoreFromLimitWindowsAt("nearly", 0, spendCapWindows(99, 12*60*60), now); nearly.usableForNewSession() {
		t.Fatalf("a cap at 99%% is usable for a new session: %+v", nearly)
	}
	if spent := ScoreFromLimitWindowsAt("spent", 0, spendCapWindows(100, 12*60*60), now); !spent.exhausted() {
		t.Fatalf("a cap at 100%% is not exhausted: %+v", spent)
	}

}

// Without another seat to prefer, the billed seat still serves: a spend cap is
// capacity, just not the capacity spent first.
func TestSpendCapSeatServesWhenNoOtherSeatCan(t *testing.T) {
	now := time.Now()
	scheduler := NewScheduler([]Score{
		ScoreFromLimitWindowsAt("billed", 0, spendCapWindows(50, 12*60*60), now),
		// Under the new-session floor, so not usable.
		ScoreFromLimitWindowsAt("subscription", 0, codexWindows(97, 5*24*60*60), now),
	})
	sorted, err := scheduler.rankAt([]account.Account{
		{ID: "subscription", AuthMode: account.AuthModeOAuth},
		{ID: "billed", AuthMode: account.AuthModeOAuth},
	}, now)
	if err != nil {
		t.Fatalf("rank: %v", err)
	}
	if sorted[0].ID != "billed" {
		t.Fatalf("ranked %q first, want billed -- the only seat above the floor", sorted[0].ID)
	}
}
