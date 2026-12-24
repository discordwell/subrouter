package proxy

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

func TestClaudeQuotaExpiryUsesLatestBindingWindowReset(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	header := http.Header{}
	header.Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
	header.Set("Anthropic-Ratelimit-Unified-5h-Reset", strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10))
	header.Set("Anthropic-Ratelimit-Unified-7d-Status", "rejected")
	header.Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(now.Add(4*time.Hour).Unix(), 10))
	if got, want := claudeExhaustionExpiry(header, now), now.Add(4*time.Hour); !got.Equal(want) {
		t.Fatalf("both binding windows: got %v, want latest %v", got, want)
	}

	fable := http.Header{}
	fable.Set("Anthropic-Ratelimit-Unified-7d_Oi-Status", "rejected")
	fable.Set("Anthropic-Ratelimit-Unified-7d_Oi-Reset", strconv.FormatInt(now.Add(3*time.Hour).Unix(), 10))
	fable.Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
	fable.Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
	// The aggregate reset belongs to a healthy window, not the exhausted
	// Fable-only bucket; it must not extend Fable's real recovery clock.
	fable.Set("Anthropic-Ratelimit-Unified-Reset", strconv.FormatInt(now.Add(7*time.Hour).Unix(), 10))
	if got := claudeExhaustionExpiryForPool(fable, now, agentclaude.FableFeature); !got.Equal(now.Add(3 * time.Hour)) {
		t.Fatalf("Fable-specific reset = %v, want +3h", got)
	}
	if got := claudeExhaustionExpiryForPool(fable, now, agentclaude.OpusFeature); !got.Equal(now.Add(selectacct.DefaultExhaustedTTL)) {
		t.Fatalf("unrelated Fable deadline affected Opus: %v", got)
	}

	opus := http.Header{}
	opus.Set("Anthropic-Ratelimit-Unified-7d_Opus-Status", "rejected")
	opus.Set("Anthropic-Ratelimit-Unified-7d_Opus-Reset", strconv.FormatInt(now.Add(5*time.Hour).Unix(), 10))
	if got := claudeExhaustionExpiryForPool(opus, now, agentclaude.OpusFeature); !got.Equal(now.Add(5 * time.Hour)) {
		t.Fatalf("Opus-specific reset = %v, want +5h", got)
	}
	opus.Set("Retry-After", "21600")
	if got := claudeExhaustionExpiryForPool(opus, now, agentclaude.OpusFeature); !got.Equal(now.Add(6 * time.Hour)) {
		t.Fatalf("longer provider Retry-After was ignored: %v", got)
	}
}

func TestHealthyOpusResponseDoesNotFailOverOnFableRejection(t *testing.T) {
	server, store := claudeFailoverServer(t)
	if _, err := store.Put("claude", "healthy-opus", "cooked@example.com", ""); err != nil {
		t.Fatal(err)
	}
	calls := 0
	transport := &stubRoundTripper{responses: func(req *http.Request) *http.Response {
		calls++
		headers := http.Header{}
		headers.Set("Anthropic-Ratelimit-Unified-Status", "allowed")
		headers.Set("Anthropic-Ratelimit-Unified-7d_Oi-Status", "rejected")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     headers,
			Body:       io.NopCloser(strings.NewReader(`{"id":"opus-answered"}`)),
			Request:    req,
		}
	}}
	proxy := usageLimitRetryTransport{
		base:        transport,
		server:      &server,
		provider:    accounts.ProviderClaude,
		agent:       "claude",
		session:     "healthy-opus",
		account:     "cooked@example.com",
		method:      http.MethodPost,
		path:        "/v1/messages",
		poolModel:   agentclaude.OpusFeature,
		maxAttempts: 3,
	}
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewBufferString(`{"model":"claude-opus-4-8"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok-cooked")
	response, err := proxy.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || calls != 1 {
		t.Fatalf("healthy Opus response=%d upstream attempts=%d, want 200 with one attempt", response.StatusCode, calls)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || !bytes.Contains(body, []byte("opus-answered")) {
		t.Fatalf("Opus output lost after unrelated Fable quota rejection: %q, err=%v", body, err)
	}
}
