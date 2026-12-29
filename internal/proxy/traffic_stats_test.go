package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A deploy reads the traffic page to see whether a new build fails more turns than the one before. So it counts each turn, no look
// at a page, and not Claude Code's own look at its start: 5,000 new chats once read as 5,000 refusals (2026-12-26). What the
// provider answered is the provider's, and a dead provider is this daemon's own failure.
func TestTheTrafficPageCountsTurnsAndWhoseFailuresTheyAre(t *testing.T) {
	var status int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	server := opencodeProviderTestServer(t, accounts.Account{ID: "kimi:main", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "key"}, accounts.ProviderKimi, upstream.URL+"/coding/v1")
	server.Traffic, server.StreamDrops, server.LocalProxyToken = NewTrafficStats(time.Now().Add(-time.Minute)), &StreamDropStats{}, "proxy-token"
	server.StreamDrops.Observe("proxy", time.Now())
	server.Bedrock = &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), Transport: bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: http.NoBody}, nil
	})}
	handler := server.Handler()
	sentBy := ""
	asks := func(method, path, token string) *httptest.ResponseRecorder {
		request := loopbackRequest(method, path, "")
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set(ClientVersionHeader, sentBy)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, request)
		return w
	}
	for _, status = range []int{http.StatusOK, http.StatusBadRequest, http.StatusServiceUnavailable} {
		if got := asks(http.MethodGet, "/kimi/models", "proxy-token").Code; got != status {
			t.Fatalf("calibration: %d, want the provider's %d", got, status)
		}
	}
	if got := asks(http.MethodPost, "/bedrock/model/anthropic.claude/invoke", "proxy-token").Code; got != http.StatusServiceUnavailable {
		t.Fatalf("calibration: %d, want the 503 of Bedrock", got) // its answers go another way than those of the accounts
	}
	sentBy = "v0.3.1"
	upstream.Close()
	if got := asks(http.MethodGet, "/kimi/models", "proxy-token").Code; got < 500 {
		t.Fatalf("calibration: with a dead provider %d", got)
	}
	asks(http.MethodPost, "/v1/messages", "another")
	if got := asks(http.MethodHead, "/", "another").Code; got != http.StatusUnauthorized {
		t.Fatalf("calibration: the look of a starting agent gets %d", got)
	}
	asks(http.MethodGet, "/_subrouter/health", "")
	var got TrafficSnapshot
	if page := asks(http.MethodGet, "/_subrouter/traffic", ""); json.Unmarshal(page.Body.Bytes(), &got) != nil {
		t.Fatalf("%d %s", page.Code, page.Body)
	}
	counts := fmt.Sprintf("%d turns %+v, failed by the provider %d and here %d, streams cut here %d", got.Requests, got.Responses, got.Upstream5xx, got.Proxy5xx, got.Streams.Proxy)
	if want := "6 turns {Class2xx:1 Class4xx:2 Class5xx:3 Other:0 SentOn:0}, failed by the provider 2 and here 1, streams cut here 1"; counts != want {
		t.Errorf("the page counts %s, want %s", counts, want)
	}
	// Whoever runs the daemon for several people sees who still has an old sr. A client can send anything as its version, and 64 are kept.
	if want := map[string]uint64{"unknown": 4, "v0.3.1": 2}; !maps.Equal(got.ClientVersions, want) {
		t.Errorf("the turns came from %v, want %v", got.ClientVersions, want)
	}
	for i := range 100 {
		sentBy = fmt.Sprintf("v9.%d", i)
		asks(http.MethodPost, "/v1/messages", "another")
	}
	if page := asks(http.MethodGet, "/_subrouter/traffic", ""); json.Unmarshal(page.Body.Bytes(), &got) != nil || len(got.ClientVersions) > 65 || got.ClientVersions["other"] < 30 {
		t.Errorf("after 100 versions the page has %d, %d of them as others", len(got.ClientVersions), got.ClientVersions["other"])
	}
	if got.UptimeSeconds < 59 || got.StartedAt == "" || got.Version == "" {
		t.Errorf("the page does not say which build it counts for, and since when: %+v", got)
	}
}

// A client that hangs up in mid-turn leaves the daemon writing a 502 to nobody. That is the client's doing: counted as the daemon's
// failure it stopped two releases (v0.1.151, v0.1.173).
func TestAClientThatLeavesIsNoFailureOfTheDaemon(t *testing.T) {
	fails := func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "failed", http.StatusBadGateway) }
	passesOn := func(w http.ResponseWriter, r *http.Request) { markUpstreamResponse(r.Context(), true); fails(w, r) }
	panics := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	broken := TrafficByClass{Class5xx: 1}
	for name, test := range map[string]struct {
		handler http.HandlerFunc
		left    bool // the client has hung up
		want    TrafficSnapshot
	}{
		"its own, to a client that left":   {fails, true, TrafficSnapshot{ClientAborts: 1}},
		"the provider's, to one that left": {passesOn, true, TrafficSnapshot{Upstream5xx: 1, Responses: broken}},
		"its front goes to another box":    {sendsOn, false, TrafficSnapshot{Responses: TrafficByClass{SentOn: 1}}},
		"a panic":                          {panics, false, TrafficSnapshot{Proxy5xx: 1, Responses: broken}},
		"a panic on a socket that was open": {func(w http.ResponseWriter, r *http.Request) { markWebSocketUpgraded(r.Context()); panics(w, r) }, false,
			TrafficSnapshot{Responses: TrafficByClass{Other: 1}}},
	} {
		stats := NewTrafficStats(time.Now())
		ctx, hangsUp := context.WithCancel(t.Context())
		if test.left {
			hangsUp()
		}
		func() {
			defer func() { _ = recover() }()
			stats.trafficCounted(test.handler).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx))
		}()
		hangsUp()
		got := stats.Snapshot(nil, time.Now())
		if got.Requests != 1 || got.Responses != test.want.Responses || got.Proxy5xx != test.want.Proxy5xx || got.Upstream5xx != test.want.Upstream5xx || got.ClientAborts != test.want.ClientAborts {
			t.Errorf("%s: counted %+v, want %+v", name, got, test.want)
		}
	}
}

// Whoever writes a stream hears that its client's connection broke, through the writer that counts.
func TestTheCountOfTrafficHidesNoBrokenStream(t *testing.T) {
	broke := errors.New("connection reset")
	NewTrafficStats(time.Now()).trafficCounted(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); !errors.Is(err, broke) {
			t.Errorf("a flush into a broken connection says %v", err)
		}
	})).ServeHTTP(brokenConnection{httptest.NewRecorder(), broke}, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
}

type brokenConnection struct {
	http.ResponseWriter
	how error
}

func (w brokenConnection) FlushError() error { return w.how }
