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

// Claude Code with CLAUDE_CODE_RETRY_WATCHDOG sleeps for the whole Retry-After before it asks again, and another account may be free
// long before (PATCHES §78). On 2026-12-22 the last account's own refusal told it to wait for the roll of the week, days away. A client
// is told a minute at most, the message has the real wait, which cmux reads, and the account rests for all of it.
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
