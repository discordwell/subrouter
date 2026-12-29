package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// Bounds on the Codex stay-on-account capacity ladder.

func codexOverloadedResponse() *http.Response {
	recorder := httptest.NewRecorder()
	codexEgressWriteOverloaded(recorder)
	return recorder.Result()
}

// The Codex same-account budget is wall clock from the first attempt, so slow
// attempts count against it, not only the waits between them.
func TestCodexCapacityStayBudgetIsWallClock(t *testing.T) {
	clock := newFakeOverloadClock()
	transport, _, calls := codexStayTransport(&CodexOverloadFailoverConfig{RetryBudget: time.Minute}, clock, nil)
	ask := transport.base
	transport.base = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		clock.now = clock.now.Add(25 * time.Second)
		return ask.RoundTrip(r)
	})
	if _, err := transport.RoundTrip(codexStayRequest(t.Context())); err != nil || *calls < 2 || *calls > 3 {
		t.Fatalf("%d attempts of 25 seconds in a budget of one minute: %v", *calls, err)
	}
}

// An egress or Azure fallback is the operator's deliberate next step for a
// shedding pool, so a turn waits seconds for its own account and not minutes.
func TestCodexWaitsLessWhereAFallbackIsConfigured(t *testing.T) {
	clock := newFakeOverloadClock()
	began := clock.now
	transport, server, _ := codexStayTransport(&CodexOverloadFailoverConfig{}, clock, nil)
	server.CodexEgress = &CodexEgressConfig{Proxies: []*url.URL{mustParseURL(t, "http://egress.example:3128")}}
	response, err := transport.RoundTrip(codexStayRequest(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if waited := clock.now.Sub(began); waited == 0 || waited > codexCapacityFallbackStayRetryBudget {
		t.Fatalf("it waited %v, want up to %v", waited, codexCapacityFallbackStayRetryBudget)
	}
}
