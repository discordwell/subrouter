package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func codexOverloadedResponse() *http.Response {
	recorder := httptest.NewRecorder()
	codexEgressWriteOverloaded(recorder)
	return recorder.Result()
}

// The Codex same-account budget is wall clock from the first attempt, so slow
// attempts count against it, not only the waits between them.
func TestCodexCapacityStayBudgetIsWallClock(t *testing.T) {
	clock := newFakeOverloadClock()
	transport, _, calls := codexStayTransport(&CodexOverloadFailoverConfig{budget: time.Minute}, clock, nil)
	ask := transport.base
	transport.base = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		clock.now = clock.now.Add(25 * time.Second)
		return ask.RoundTrip(r)
	})
	if _, err := transport.RoundTrip(codexStayRequest(t.Context())); err != nil || *calls < 2 || *calls > 3 {
		t.Fatalf("%d attempts of 25 seconds in a budget of one minute: %v", *calls, err)
	}
}

// A client that leaves while its turn waits for room ends the wait, and is
// no longer counted among those that wait.
func TestAClientThatLeavesEndsTheWaitForRoom(t *testing.T) {
	ctx, leaves := context.WithCancel(t.Context())
	transport, server, tries := codexStayTransport(&CodexOverloadFailoverConfig{}, newFakeOverloadClock(), func(ctx context.Context, _ time.Duration) bool {
		leaves()
		return ctx.Err() == nil
	})
	if response, _ := transport.RoundTrip(codexStayRequest(ctx)); response != nil {
		response.Body.Close()
	}
	if held := server.overloadHeld.Load(); *tries != 1 || held != 0 {
		t.Fatalf("%d tries and %d turns that wait after the client left, want 1 and 0", *tries, held)
	}
}
