package proxy

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// codexSpendControlUsageFixture is a sanitized copy of a real
// GET /backend-api/wham/usage response for a usage-based business seat
// (plan_type self_serve_business_usage_based). Identity fields were replaced;
// the quota shape is verbatim: rate_limit is null and the only budget is
// spend_control.individual_limit with string-encoded amounts.
const codexSpendControlUsageFixture = `{
  "user_id": "user-redacted",
  "account_id": "acct-redacted",
  "email": "seat@example.com",
  "plan_type": "self_serve_business_usage_based",
  "rate_limit": null,
  "code_review_rate_limit": null,
  "additional_rate_limits": null,
  "model_usage": {"gpt-6-astra": {"available": true, "available_at": null, "credits_would_enable": false}},
  "credits": {"has_credits": true, "unlimited": false, "overage_limit_reached": false, "balance": null},
  "spend_control": {
    "reached": false,
    "individual_limit": {
      "source": "workspace_spend_controls",
      "limit": "25000",
      "used": "24745.309142947197",
      "remaining": "254.69085705280304",
      "used_percent": 99,
      "remaining_percent": 1,
      "reset_after_seconds": 2190075,
      "reset_at": 1790812800
    }
  },
  "rate_limit_reached_type": null,
  "promo": null,
  "rate_limit_reset_credits": {"available_count": 0, "applicable_available_count": 0}
}`

type spendControlRoundTripper string

func (body spendControlRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(body))),
	}, nil
}

// codexMixedSubscriptionUsageFixture is a Business/Team-shaped response that
// carries BOTH included-usage windows and workspace spend controls (the shape
// codex-cli's RateLimitSnapshot models: primary/secondary next to
// individual_limit + spend_control_reached). Included usage is 80% free; the
// spend cap, which only governs overage credits consumed after included usage
// is gone, is at 90% and reached.
const codexMixedSubscriptionUsageFixture = `{
  "plan_type": "business",
  "rate_limit": {
    "allowed": true,
    "limit_reached": false,
    "primary_window": {"used_percent": 20, "limit_window_seconds": 18000, "reset_after_seconds": 3600},
    "secondary_window": {"used_percent": 15, "limit_window_seconds": 604800, "reset_after_seconds": 600000}
  },
  "additional_rate_limits": null,
  "credits": {"has_credits": true, "unlimited": false, "overage_limit_reached": true, "balance": null},
  "spend_control": {
    "reached": true,
    "individual_limit": {
      "source": "workspace_spend_controls",
      "limit": "500", "used": "450", "remaining": "50",
      "used_percent": 90, "remaining_percent": 10,
      "reset_after_seconds": 2190075, "reset_at": 1790812800
    }
  }
}`

// A business seat whose included windows are 80% free takes new chats although
// its extra money is spent: that cap governs only what comes after them.
func TestCodexSpendControlDoesNotDemoteSubscriptionSeat(t *testing.T) {
	client := &http.Client{Transport: spendControlRoundTripper(codexMixedSubscriptionUsageFixture)}
	seat := accounts.Account{ID: "mixed", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "test-token"}
	details, err := accounts.FetchCodexUsageDetails(t.Context(), client, seat)
	if err != nil {
		t.Fatal(err)
	}
	score := scoreFromUsageWindows(accounts.ProviderCodex, "mixed", details.Windows)
	if score.Headroom < 0.79 || !selectacct.NewScheduler([]selectacct.Score{score}).UsableForNewSession(accounts.ProviderCodex, "mixed") {
		t.Fatalf("score %+v from the windows %+v, want 80%% free and usable", score, details.Windows)
	}
}

// spendPoolUsage serves GET /backend-api/wham/usage per account, keyed by the
// email in the bearer JWT (emailFromTestJWT), so one fake upstream measures a
// whole pool through the daemon's real usage sweep.
func spendPoolUsage(t *testing.T, bodies map[string]string) proxyRoundTripFunc {
	t.Helper()
	return proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, ok := bodies[emailFromTestJWT(req.Header.Get("Authorization"))]
		if req.URL.Path != "/backend-api/wham/usage" || !ok {
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
}

// A usage-based seat has no windows but a spending cap. One at 99% of it read
// as wholly free (§42), so every new session went to it and a peer was offered
// it. The sweep's usage read makes it an account-wide window: new sessions go
// to a seat with more left, and usage-status calls it unusable.
func TestUsageSweepPublishesASpendCappedSeatAsUnusable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// handleUsageStatus also sweeps the Claude profiles, and the profile store
	// honours SUBROUTER_STATE_DIR before HOME.
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir()}
	for _, email := range []string{"spend@example.com", "low@example.com"} {
		if err := store.SaveStored(proxyStoredOAuthAccount(email, "fresh", time.Now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	client := &http.Client{Transport: spendPoolUsage(t, map[string]string{
		"spend@example.com": codexSpendControlUsageFixture,
		// Not usable either, with 4% of its week, but further from empty.
		"low@example.com": `{"plan_type": "pro", "rate_limit": {"allowed": true, "limit_reached": false,
			"primary_window": {"used_percent": 96, "limit_window_seconds": 604800, "reset_after_seconds": 200000}}}`,
	})}
	pool := storedPoolAccounts(t, store)
	server := Server{
		AccountRef:    NewAccountRef(store, pool, client),
		SchedulerRef:  selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		UsageScoreTTL: time.Nanosecond,
		// The stored tokens are an hour from expiry; keep the sweep off the
		// token endpoint so only the usage read is faked.
		RefreshAccountFn: func(_ context.Context, account accounts.Account) (accounts.Account, error) {
			return account, nil
		},
	}
	server.SchedulerRef.SetUpdatedAt(time.Time{})
	server.refreshUsageScoresIfStale(t.Context())
	if picked, err := pickRoutingAccount(server.SchedulerRef.Get(), pool); err != nil || picked.ID != "low@example.com" {
		t.Fatalf("a new session goes to %q (err %v), want low@example.com (4%% left beats 1%%)", picked.ID, err)
	}
	row := planChangeUsageStatusRow(t, server, "spend@example.com")
	if !slices.ContainsFunc(row.Windows, func(w accounts.UsageWindow) bool {
		return w.Name == accounts.CodexSpendWindowName && w.UsedPercent == 99 && w.Feature == ""
	}) {
		t.Errorf("usage-status windows = %+v, want an account-wide spend window at 99%%", row.Windows)
	}
	if norm := row.Normalized; norm == nil || !norm.Fresh || norm.Usable || norm.NewSession == nil || norm.NewSession.Eligible {
		t.Errorf("usage-status says %+v of the seat, want a fresh reading, unusable and not offered to a peer", norm)
	}
}

// The daemon's scoring of a fetched usage-based seat must not pace its spend
// cap: the conversion carries the mark (selectacct.LimitWindow.SpendCap) that
// keeps it out of the weekly binding. Paced, a seat half through its cap 12h
// before reset_at was in endgame drain -- tier 0, drained first, the verdict
// peers read said burndown -- and won the pick over a Pro seat with 60% of its
// prepaid week left: billed usage spent while prepaid budget expired.
func TestSpendCappedSeatNeverOutranksASubscriptionWeekAtMonthEnd(t *testing.T) {
	body := strings.NewReplacer(`"used_percent": 99`, `"used_percent": 50`, `"reset_after_seconds": 2190075`, `"reset_after_seconds": 43200`).Replace(codexSpendControlUsageFixture)
	client := &http.Client{Transport: spendControlRoundTripper(body)}
	details, err := accounts.FetchCodexUsageDetails(context.Background(), client, accounts.Account{ID: "billed", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	if len(details.Windows) != 1 || details.Windows[0].Name != accounts.CodexSpendWindowName ||
		details.Windows[0].UsedPercent != 50 || details.Windows[0].ResetAfterSeconds != 43200 {
		t.Fatalf("fixture drift: windows = %+v, want one spend window at 50%% with 12h to reset", details.Windows)
	}

	now := time.Now()
	billed := scoreFromUsageWindows(accounts.ProviderCodex, "billed", details.Windows)
	billed.Fresh = true
	subscription := scoreFromUsageWindows(accounts.ProviderCodex, "subscription", []accounts.UsageWindow{
		{Name: "primary", UsedPercent: 40, LimitWindowSeconds: 604800, ResetAfterSeconds: 5 * 24 * 60 * 60},
	})
	subscription.Fresh = true
	scheduler := selectacct.NewScheduler([]selectacct.Score{billed, subscription})

	if billed.InEndgameWindow(now) {
		t.Fatalf("a spend cap 12h from reset_at is in the endgame window: %+v", billed)
	}
	if verdict := scheduler.NewSessionVerdict(accounts.ProviderCodex, "billed", now); verdict.Burndown || !verdict.Eligible {
		t.Fatalf("published verdict = %+v, want eligible, not burndown", verdict)
	}
	picked, err := scheduler.Pick([]account.Account{
		{ID: "billed", Provider: account.ProviderCodex, AuthMode: account.AuthModeOAuth},
		{ID: "subscription", Provider: account.ProviderCodex, AuthMode: account.AuthModeOAuth},
	})
	if err != nil {
		t.Fatal(err)
	}
	if picked.ID != "subscription" {
		t.Fatalf("Pick chose %q, want the subscription seat: its prepaid week expires, the billed cap does not", picked.ID)
	}
}
