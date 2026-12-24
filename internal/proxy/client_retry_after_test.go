package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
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

// The last account's own refusal is capped the same way: Anthropic's 429 told
// the client to wait for the roll of the week, days away.
func TestTheLastAccountsOwnLimitTellsAnEndClientToWaitAtMostTheCap(t *testing.T) {
	const days = 3 * 24 * 3600
	limit := func(wait int, answer http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", strconv.Itoa(wait))
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day")
			w.Header().Set("Anthropic-Ratelimit-Unified-Reset", strconv.FormatInt(time.Now().Add(time.Duration(wait)*time.Second).Unix(), 10))
			answer(w, r)
		}
	}
	const words = "This request would exceed your account's rate limit. Please try again later."
	plain, packed := answerError(http.StatusTooManyRequests, "rate_limit_error", words), gzipped(http.StatusTooManyRequests, "rate_limit_error", words)
	for name, tc := range map[string]struct {
		upstream   http.HandlerFunc
		cap        time.Duration
		hop        string
		wantHeader string
		told       bool // the body has the real wait added
	}{
		"days":                       {upstream: limit(days, plain), cap: time.Minute, wantHeader: "60", told: true},
		"days, packed":               {upstream: limit(days, packed), cap: time.Minute, wantHeader: "60", told: true},
		"half a minute":              {upstream: limit(30, plain), cap: time.Minute, wantHeader: "30"},
		"days, with the cap off":     {upstream: limit(days, plain), wantHeader: strconv.Itoa(days)},
		"days, for a peer's forward": {upstream: limit(days, plain), cap: time.Minute, hop: "1", wantHeader: strconv.Itoa(days)},
	} {
		t.Run(name, func(t *testing.T) {
			server := newSocketGuardRig(t, socketGuardOptions{upstream: tc.upstream}).server
			server.ClientRetryAfterMax = tc.cap
			daemon := httptest.NewServer(server.Handler())
			defer daemon.Close()
			request, err := http.NewRequest(http.MethodPost, daemon.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5-6","messages":[]}`))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("X-Claude-Code-Session-Id", "s1")
			if tc.hop != "" {
				request.Header.Set(remotePoolHopHeader, tc.hop)
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if got := response.Header.Get("Retry-After"); response.StatusCode != http.StatusTooManyRequests || got != tc.wantHeader {
				t.Errorf("%d with Retry-After %q, want 429 with %s", response.StatusCode, got, tc.wantHeader)
			}
			if got := response.Header.Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
				t.Errorf("the provider's own headers are gone: %q", got)
			}
			said := agentclaude.ParseErrorEnvelope(body)
			want := words
			if tc.told {
				want += fmt.Sprintf(" (retry after %ds)", days)
			}
			if said.Type != "rate_limit_error" || said.Message != want {
				t.Errorf("body %s; want the message %q", body, want)
			}
			// The account itself is held for the whole wait.
			until, _ := server.SchedulerRef.ExplicitBlockedUntilFor(accounts.ProviderClaude, socketGuardAccount, "", time.Now())
			if wait := time.Until(until); tc.wantHeader != "30" && wait < 2*24*time.Hour {
				t.Errorf("the account is held for %v", wait)
			}
		})
	}
}
