package selectacct

import (
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

// The point of Explain is that it is not a second ranking rule. These tests pin
// that: if someone reintroduces a private comparator in either function, the
// randomised agreement test fails.

func explainAccount(id string, provider account.Provider) account.Account {
	return account.Account{ID: id, Provider: provider, AuthMode: account.AuthModeOAuth}
}

// TestExplainSurfacesEndgameReason pins that a real clause, not the tie
// fallback, is reported when one actually decides.
func TestExplainSurfacesEndgameReason(t *testing.T) {
	now := time.Now()
	candidates := []account.Account{
		explainAccount("steady", account.ProviderClaude),
		explainAccount("rolling", account.ProviderClaude),
	}
	scores := []Score{
		{AccountID: "steady", Provider: account.ProviderClaude, Headroom: 0.9, ShortHeadroom: 0.9,
			ShortWindowSeconds: 18000, ShortResetAfterSeconds: 9000,
			WeeklyHeadroom: 0.9, WeeklyResetAt: now.Add(6 * 24 * time.Hour), Fresh: true},
		{AccountID: "rolling", Provider: account.ProviderClaude, Headroom: 0.3, ShortHeadroom: 0.9,
			ShortWindowSeconds: 18000, ShortResetAfterSeconds: 9000,
			WeeklyHeadroom: 0.3, WeeklyResetAt: now.Add(3 * time.Hour), Fresh: true},
	}
	explained, err := NewScheduler(scores).Explain(candidates)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if explained[0].Account.ID != "rolling" {
		t.Fatalf("endgame account should rank first, got %q", explained[0].Account.ID)
	}
	want := "inside its weekly roll window; that budget expires either way"
	if explained[0].Reason != want {
		t.Fatalf("reason = %q, want %q", explained[0].Reason, want)
	}
}
