package proxy

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
)

// Anthropic names a time for each limit of an account. A refusal holds until the last of those that the turn met: what the other
// limits say, and what another model's says, is none of its business.
func TestARefusalHoldsUntilTheLimitsThatItMetRoll(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	const h = time.Hour
	for name, c := range map[string]struct {
		met, well map[string]time.Duration
		again     time.Duration // Retry-After
		model     string
		holds     time.Duration
	}{
		"five hours and the week":         {met: map[string]time.Duration{"-5h": h / 2, "-7d": 4 * h}, holds: 4 * h},
		"Fable's, for Fable":              {met: map[string]time.Duration{"-7d_oi": 3 * h}, well: map[string]time.Duration{"-5h": h, "-7d": 9 * h, "": 7 * h}, model: models.Fable, holds: 3 * h},
		"Fable's, for Opus":               {met: map[string]time.Duration{"-7d_oi": 3 * h}, well: map[string]time.Duration{"-5h": h, "-7d": 9 * h, "": 7 * h}, model: models.Opus, holds: selectacct.DefaultExhaustedTTL},
		"Opus's":                          {met: map[string]time.Duration{"-7d_opus": 5 * h}, model: models.Opus, holds: 5 * h},
		"Opus's, and to come again later": {met: map[string]time.Duration{"-7d_opus": 5 * h}, again: 6 * h, model: models.Opus, holds: 6 * h},
	} {
		header := http.Header{}
		for status, windows := range map[string]map[string]time.Duration{"rejected": c.met, "allowed": c.well} {
			for window, in := range windows {
				header.Set("Anthropic-Ratelimit-Unified"+window+"-Reset", strconv.FormatInt(now.Add(in).Unix(), 10))
				if window != "" {
					header.Set("Anthropic-Ratelimit-Unified"+window+"-Status", status)
				}
			}
		}
		if c.again > 0 {
			header.Set("Retry-After", strconv.Itoa(int(c.again.Seconds())))
		}
		if got := claudeExhaustionExpiryForPool(header, now, c.model).Sub(now); got != c.holds {
			t.Errorf("%s: the account is held off for %v, want %v", name, got, c.holds)
		}
	}
}

// A good answer to an Opus turn may name Fable's week as spent. It goes to the client and not to another account.
func TestHealthyOpusResponseDoesNotFailOverOnFableRejection(t *testing.T) {
	server, _ := claudeFailoverServer(t)
	stub := &stubRoundTripper{responses: func(*http.Request) *http.Response {
		header := http.Header{"Anthropic-Ratelimit-Unified-Status": {"allowed"}, "Anthropic-Ratelimit-Unified-7d_oi-Status": {"rejected"}}
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader("opus-answered"))}
	}}
	response, err := usageLimitRetryTransport{
		base: stub, server: &server, provider: accounts.ProviderClaude, agent: "claude", session: "healthy-opus", account: "cooked@example.com",
		method: http.MethodPost, path: "/v1/messages", poolModel: models.Opus, maxAttempts: 3,
	}.RoundTrip(claudeCostTierRequest(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if body, err := io.ReadAll(response.Body); err != nil || string(body) != "opus-answered" || stub.calls != 1 {
		t.Fatalf("the client gets %q (err %v) after %d attempts, want the answer of the only one", body, err, stub.calls)
	}
}
