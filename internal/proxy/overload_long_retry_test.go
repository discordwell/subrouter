package proxy

import (
	"bytes"
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// The Codex same-account capacity wait. Clocks and sleeps are injected; nothing
// here really waits.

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
	server := &Server{CodexOverloadFailover: config, overloadHeld: new(atomic.Int64)}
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
	if waited < time.Minute || waited > codexCapacityStayMaxWait || *tries < int(waited/(20*time.Second)) || *tries > int(waited/(5*time.Second)) {
		t.Errorf("%d tries in %v, want a few each minute until %v", *tries, waited, codexCapacityStayMaxWait)
	}
}

// A client that leaves during the wait is not counted as waiting any longer.
func TestCodexCapacityWaitEndsWithTheClient(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	transport, server, tries := codexStayTransport(&CodexOverloadFailoverConfig{}, newFakeOverloadClock(), func(ctx context.Context, _ time.Duration) bool {
		cancel()
		return ctx.Err() == nil
	})
	if response, _ := transport.RoundTrip(codexStayRequest(ctx)); response != nil {
		response.Body.Close()
	}
	if held := server.overloadHeld.Load(); held != 0 || *tries != 1 {
		t.Fatalf("%d tries, and %d still count as waiting", *tries, held)
	}
}
