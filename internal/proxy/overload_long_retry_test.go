package proxy

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"
)

// The Codex same-account capacity wait is long by default (4m), capped in
// wall-clock time, unbounded with max-wait 0, and visible: a gauge of held
// requests. Clocks and sleeps are injected; nothing here really waits.
// Upstream manaflow-ai/subrouter #389 (overload_long_retry_test.go as at
// c9303d3), Codex tests only (PATCHES section 27).

// fakeOverloadClock is an injected clock that the fake sleep advances.
type fakeOverloadClock struct {
	now time.Time
}

func newFakeOverloadClock() *fakeOverloadClock {
	return &fakeOverloadClock{now: time.Unix(1_800_000_000, 0)}
}

func (c *fakeOverloadClock) Now() time.Time { return c.now }

// codexStayTransport is the capacity layer with the failover off, an
// injected clock and a sleep that advances it.
func codexStayTransport(config *CodexOverloadFailoverConfig, clock *fakeOverloadClock, onSleep func(context.Context, time.Duration) bool) (codexOverloadFailoverTransport, *Server, *int) {
	calls := 0
	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return codexOverloadedResponse(), nil
	})
	server := &Server{CodexOverloadFailover: config, overloadHeld: newOverloadHeldGauge()}
	transport := codexOverloadFailoverTransport{
		base: base, server: server, account: "codex-account-0", poolModel: "gpt-6-astra",
		now: clock.Now,
		sleep: func(ctx context.Context, d time.Duration) bool {
			clock.now = clock.now.Add(d)
			if onSleep != nil {
				return onSleep(ctx, d)
			}
			return ctx.Err() == nil
		},
	}
	return transport, server, &calls
}

func codexStayRequest(ctx context.Context) *http.Request {
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://chatgpt.example/responses", bytes.NewReader([]byte(`{}`)))
	return request
}

// With the failover off, a Codex turn at capacity is sent again for minutes, with
// seconds between the tries, and then the client gets the refusal.
func TestCodexCapacityRefusalIsRetriedForMinutesThenPassedOn(t *testing.T) {
	clock := newFakeOverloadClock()
	started := clock.now
	transport, _, tries := codexStayTransport(&CodexOverloadFailoverConfig{}, clock, nil)
	response, err := transport.RoundTrip(codexStayRequest(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if want := codexOverloadedResponse().StatusCode; response.StatusCode != want {
		t.Errorf("the client got status %d, want the provider's %d", response.StatusCode, want)
	}
	waited := clock.now.Sub(started)
	if waited < time.Minute || waited > codexCapacityDefaultStayMaxWait || *tries < int(waited/(20*time.Second)) || *tries > int(waited/(5*time.Second)) {
		t.Errorf("%d tries in %v, want a few each minute until %v", *tries, waited, codexCapacityDefaultStayMaxWait)
	}
}

// StayMaxWait sets the Codex cap; StayUnbounded runs until the client
// cancels, and the cancel returns promptly and releases the gauge.
func TestCodexCapacityStayMaxWaitAndUnbounded(t *testing.T) {
	clock := newFakeOverloadClock()
	started := clock.now
	transport, _, _ := codexStayTransport(&CodexOverloadFailoverConfig{StayMaxWait: 30 * time.Second}, clock, nil)
	response, err := transport.RoundTrip(codexStayRequest(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if elapsed := clock.now.Sub(started); elapsed > 30*time.Second || elapsed < 15*time.Second {
		t.Fatalf("ladder waited %v, want it capped at 30s", elapsed)
	}

	clock = newFakeOverloadClock()
	started = clock.now
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	retries := 0
	var server *Server
	transport, server, _ = codexStayTransport(&CodexOverloadFailoverConfig{StayUnbounded: true}, clock, func(ctx context.Context, _ time.Duration) bool {
		retries++
		if retries == 500 { // well over an hour of simulated waiting
			cancel()
		}
		return ctx.Err() == nil
	})
	response, _ = transport.RoundTrip(codexStayRequest(ctx))
	if response != nil && response.Body != nil {
		response.Body.Close()
	}
	if retries != 500 || clock.now.Sub(started) < time.Hour {
		t.Fatalf("retries = %d over %v, want 500 retries past an hour until the cancel", retries, clock.now.Sub(started))
	}
	if got := server.overloadHeld.codex.Load(); got != 0 {
		t.Fatalf("gauge after cancel = %d, want 0", got)
	}
}
