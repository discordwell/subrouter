package proxy

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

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

// A Codex turn that keeps its account at capacity is sent again for minutes, with
// seconds between the tries, and then the client gets the refusal. Where Azure or an exit
// can take it, that comes after seconds.
func TestCodexCapacityRefusalIsRetriedForMinutesThenPassedOn(t *testing.T) {
	azure := &AzureCodexConfig{Endpoints: []AzureCodexEndpoint{{BaseURL: mustParseURL(t, "https://azure.example/openai/v1"), APIKey: "key"}}}
	exit := &CodexEgressConfig{Proxies: []*url.URL{mustParseURL(t, "http://egress.example:3128")}}
	for name, c := range map[string]struct {
		azure       *AzureCodexConfig
		exit        *CodexEgressConfig
		least, most time.Duration
	}{
		"nobody else": {nil, nil, time.Minute, codexCapacityStayMaxWait},
		"Azure":       {azure, nil, time.Second, codexCapacityQuickBudget},
		"an exit":     {nil, exit, time.Second, codexCapacityQuickBudget},
	} {
		clock := newFakeOverloadClock()
		started := clock.now
		transport, server, tries := codexStayTransport(&CodexOverloadFailoverConfig{}, clock, nil)
		server.AzureCodex, server.CodexEgress = c.azure, c.exit
		response, err := transport.RoundTrip(codexStayRequest(context.Background()))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if want := codexOverloadedResponse().StatusCode; response.StatusCode != want {
			t.Errorf("%s: the client got status %d, want the provider's %d", name, response.StatusCode, want)
		}
		if waited := clock.now.Sub(started); waited < c.least || waited > c.most || *tries < 3 || *tries > 5+int(waited/(5*time.Second)) {
			t.Errorf("%s: %d tries in %v, want a few each minute until %v", name, *tries, waited, c.most)
		}
	}
}
