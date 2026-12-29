package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/models"
)

// PATCHES §78. A Claude Code session with CLAUDE_CODE_RETRY_WATCHDOG sleeps
// the whole Retry-After of a 503 before it tries again, so the daemon tells
// an end client to wait at most ClientRetryAfterMax in its own 503s: the
// spent pool's answer and the stranded give-up. The body keeps the real wait
// ("(retry after Ns)", which cmux parses), and a peer daemon's forward
// (X-Pool-Hop) gets the header as before.

// retryAfterBodySeconds is the N of the body's "(retry after Ns)".
func retryAfterBodySeconds(t *testing.T, body string) int64 {
	t.Helper()
	match := retryAfterToken.FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("body has no %q token: %q", retryAfterToken, body)
	}
	seconds, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return seconds
}

// near fails unless got is within two seconds of want.
func near(t *testing.T, what string, got int64, want time.Duration) {
	t.Helper()
	if diff := got - int64(want.Seconds()); diff < -2 || diff > 2 {
		t.Fatalf("%s = %ds, want about %ds", what, got, int64(want.Seconds()))
	}
}

// The last account's own refusal is capped the same way: on 2026-12-22
// Anthropic's 429 told the client to wait for the roll of the week, days away.
// The real wait is in the message, and the account is held for all of it.
func TestTheLastAccountsOwnLimitTellsAnEndClientToWaitAtMostTheCap(t *testing.T) {
	const days = 3 * 24 * 3600
	limit := answerError(http.StatusTooManyRequests, "rate_limit_error", "Please try again later.")
	server := newSocketGuardRig(t, socketGuardOptions{upstream: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", strconv.Itoa(days))
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day")
		w.Header().Set("Anthropic-Ratelimit-Unified-Reset", strconv.FormatInt(time.Now().Add(days*time.Second).Unix(), 10))
		limit(w, r)
	}}).server
	server.ClientRetryAfterMax = time.Minute
	response := postClaudeTurn(t, server.Handler(), "s1")
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got := response.Header.Get("Retry-After"); response.StatusCode != http.StatusTooManyRequests || got != "60" {
		t.Errorf("%d with Retry-After %q, want 429 with 60", response.StatusCode, got)
	}
	if want := fmt.Sprintf("Please try again later. (retry after %ds)", days); agentclaude.ParseErrorEnvelope(body).Message != want {
		t.Errorf("body %s; want the message %q", body, want)
	}
	if until, _ := server.SchedulerRef.ExplicitBlockedUntilFor(accounts.ProviderClaude, socketGuardAccount, models.Opus, time.Now()); time.Until(until) < 2*24*time.Hour {
		t.Errorf("the account is held for Opus until %v, want the whole wait", until)
	}
}
