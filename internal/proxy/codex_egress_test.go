package proxy

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

const codexEgressHeader = "X-Test-Egress"

// codexEgressTestProxy is a plain HTTP forward proxy: Go's transport sends an
// absolute-URI request to it for http:// targets, which is enough to prove the
// request left through the egress. It stamps the region name on the way out.
func codexEgressTestProxy(t *testing.T, name string, calls *atomic.Int32) *url.URL {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !r.URL.IsAbs() {
			http.Error(w, "proxy expects an absolute URI", http.StatusBadRequest)
			return
		}
		forward, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		forward.Header = r.Header.Clone()
		forward.Header.Set(codexEgressHeader, name)
		response, err := http.DefaultTransport.RoundTrip(forward)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for key, values := range response.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}))
	t.Cleanup(server.Close)
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func codexEgressServer(t *testing.T, poolURL *url.URL, proxies []*url.URL, accountCount int) Server {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	pool := make([]accounts.Account, 0, accountCount)
	for index := range accountCount {
		pool = append(pool, accounts.Account{
			ID:       fmt.Sprintf("codex-account-%d", index),
			AuthMode: accounts.AuthModeOAuth,
			Token:    fmt.Sprintf("oauth-token-%d", index),
		})
	}
	server := Server{
		CodexUpstream: poolURL,
		Accounts:      pool,
		Sessions:      store,
		Scheduler:     selectacct.NewScheduler(nil),
		MaxBodyBytes:  1 << 20,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		// The fallbacks are under test, not the default capacity retry in
		// front of them; tests that want it replace this (upstream #389).
		CodexOverloadFailover: withoutCapacityRetry(),
	}
	if len(proxies) > 0 {
		server.CodexEgress = &CodexEgressConfig{Proxies: proxies}
	}
	return server
}

// withoutCapacityRetry leaves the capacity layer installed but with no time
// to retry, so a capacity failure goes straight on to the fallbacks.
func withoutCapacityRetry() *CodexOverloadFailoverConfig {
	return &CodexOverloadFailoverConfig{budget: time.Nanosecond}
}

func codexEgressWriteOverloaded(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
	_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\",\"message\":\"capacity\"}}}\n\n")
}

func codexEgressWriteCompleted(w http.ResponseWriter, region string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
	_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"served-from-"+region+"\"}]}]}}\n\n")
}

func codexEgressPost(t *testing.T, proxyURL, sessionID string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, proxyURL+"/responses",
		strings.NewReader(`{"model":"gpt-6-astra","session_id":"`+sessionID+`","input":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

// The pool has no room, in whichever form it says so. The same request replayed through the Frankfurt egress
// completes, and the session sticks to that egress so the next turn skips the pool.
func TestCodexEgressReplaysACapacityFailureAndPinsTheSession(t *testing.T) {
	for name, noRoom := range map[string]func(http.ResponseWriter){
		"in a stream": codexEgressWriteOverloaded,
		"a 503": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"server_is_overloaded"}}`)
		},
		"a 200 with an error": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"error":{"code":"server_is_overloaded","message":"busy"}}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var direct, fraCalls atomic.Int32
			pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if region := r.Header.Get(codexEgressHeader); region != "" {
					codexEgressWriteCompleted(w, region)
					return
				}
				direct.Add(1)
				noRoom(w)
			}))
			defer pool.Close()
			fra := codexEgressTestProxy(t, "fra", &fraCalls)
			proxy := httptest.NewServer(codexEgressServer(t, mustParseURL(t, pool.URL), []*url.URL{fra}, 1).Handler())
			defer proxy.Close()
			for turn := int32(1); turn <= 2; turn++ {
				status, body := codexEgressPost(t, proxy.URL, "session-1")
				if status != http.StatusOK || !strings.Contains(body, "served-from-fra") || strings.Contains(body, "server_is_overloaded") {
					t.Fatalf("turn %d: status=%d body=%s, want the Frankfurt stream alone", turn, status, body)
				}
				if direct.Load() != 1 || fraCalls.Load() != turn {
					t.Fatalf("turn %d: the pool was asked %d times and Frankfurt %d, want 1 and %d", turn, direct.Load(), fraCalls.Load(), turn)
				}
			}
		})
	}
}

// Quota is account state, not region state: it must reach the layers that
// mark the account exhausted, never an egress.
func TestCodexEgressIgnoresQuotaFailures(t *testing.T) {
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","message":"quota"}}`)
	}))
	defer pool.Close()
	poolURL, _ := url.Parse(pool.URL)
	var calls atomic.Int32
	fra := codexEgressTestProxy(t, "fra", &calls)
	proxy := httptest.NewServer(codexEgressServer(t, poolURL, []*url.URL{fra}, 1).Handler())
	defer proxy.Close()

	status, _ := codexEgressPost(t, proxy.URL, "session-5")
	if status != http.StatusTooManyRequests {
		t.Fatalf("status=%d, want the pool's 429", status)
	}
	if calls.Load() != 0 {
		t.Fatalf("egress calls=%d, want 0 for a quota failure", calls.Load())
	}
}

// A password never goes over a plain connection to an exit, where each host on the way can read it.
func TestAnExitWithAPasswordNeedsTLS(t *testing.T) {
	if got, err := ParseCodexEgressProxies("https://name:secret@fra.example:3128, http://tyo.example:3128"); err != nil || len(got) != 2 {
		t.Fatalf("%v, %v", got, err)
	}
	if got, err := ParseCodexEgressProxies("http://name:secret@fra.example:3128"); err == nil {
		t.Fatalf("a password on a plain connection was taken: %v", got)
	}
}

// A pinned session whose egress answers a usage limit must not get that 429:
// quota follows the account, so the pin is dropped and the account failover
// beneath it moves the request to another account.
// Only this and TestUpstreamStackPinnedEgressDropsPinOnAccountFailure see a chat stay at an exit whose account is spent.
func TestCodexEgressPinDropsOnUsageLimitAndFailsOverAccount(t *testing.T) {
	for name, refuses := range map[string]says{
		"as a 429":     poolSpent,
		"inside a 200": opens(`{"type":"response.created"}`, `{"type":"response.failed","response":{"error":{"code":"usage_limit_reached"}}}`),
	} {
		t.Run(name, func(t *testing.T) { anExitMeetsALimit(t, refuses) })
	}
}

func anExitMeetsALimit(t *testing.T, refuses says) {
	var mu sync.Mutex
	var seen []string
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		seen = append(seen, token+"@"+r.Header.Get(codexEgressHeader))
		mu.Unlock()
		if token == "oauth-token-0" {
			refuses(w, azureCall{}, 0)
			return
		}
		codexEgressWriteCompleted(w, token)
	}))
	defer pool.Close()
	poolURL, _ := url.Parse(pool.URL)
	var calls atomic.Int32
	fra := codexEgressTestProxy(t, "fra", &calls)
	server := codexEgressServer(t, poolURL, []*url.URL{fra}, 2)
	if _, err := server.Sessions.Put("codex", "session-p", "codex-account-0", ""); err != nil {
		t.Fatal(err)
	}
	server.codexEgressSessions = newAzureCodexSticky()
	server.codexEgressSessions.pin(azureCodexSessionKeyFor("codex", "session-p"), 0)
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()

	status, body := codexEgressPost(t, proxy.URL, "session-p")
	if status != http.StatusOK || !strings.Contains(body, "served-from-oauth-token-1") {
		t.Fatalf("status=%d body=%s, want completion from account 1 after the pinned egress hit a usage limit", status, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 || !strings.HasPrefix(seen[0], "oauth-token-0@fra") || !strings.HasPrefix(seen[len(seen)-1], "oauth-token-1@") {
		t.Fatalf("pool saw %v, want the pinned egress attempt on account 0 then account 1", seen)
	}
	if _, pinned := server.codexEgressSessions.lookup(azureCodexSessionKeyFor("codex", "session-p")); pinned {
		t.Fatal("pin should be dropped after an account-level failure")
	}
}

// A shortage everywhere does not hold a turn for a walk around the world, one whose session is pinned to an
// egress included. In between that one asks the pool, which leaves through a region too while local is cooling.
func TestCodexEgressCapsAttemptsPerRequest(t *testing.T) {
	for name, pinned := range map[string]bool{"a new session": false, "a pinned one": true} {
		t.Run(name, func(t *testing.T) {
			var shortage atomic.Bool
			shortage.Store(!pinned)
			pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if region := r.Header.Get(codexEgressHeader); region != "" && !shortage.Load() {
					codexEgressWriteCompleted(w, region)
					return
				}
				codexEgressWriteOverloaded(w)
			}))
			defer pool.Close()
			var calls atomic.Int32
			proxies := make([]*url.URL, 0, 8)
			for index := range 8 {
				proxies = append(proxies, codexEgressTestProxy(t, fmt.Sprintf("region-%d", index), &calls))
			}
			server := codexEgressServer(t, mustParseURL(t, pool.URL), proxies, 1)
			server.CodexEgress.MaxAttempts = 3
			proxy := httptest.NewServer(server.Handler())
			defer proxy.Close()
			want := int32(server.CodexEgress.MaxAttempts)
			if pinned {
				if status, body := codexEgressPost(t, proxy.URL, "session-cap"); status != http.StatusOK || !strings.Contains(body, "served-from-") {
					t.Fatalf("status=%d body=%s, want an egress stream that pins the session", status, body)
				}
				shortage.Store(true)
				calls.Store(0)
				want++
			}
			if status, body := codexEgressPost(t, proxy.URL, "session-cap"); status != http.StatusOK || !strings.Contains(body, "server_is_overloaded") || calls.Load() != want {
				t.Fatalf("status=%d body=%s after %d calls, want the pool's own failure after %d", status, body, calls.Load(), want)
			}
		})
	}
}

// A region that just failed for capacity is tried after the healthy ones, so
// new sessions stop starting there while it cools.
func TestCodexEgressSkipsCoolingRegionForNewSessions(t *testing.T) {
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if region := r.Header.Get(codexEgressHeader); region == "tyo" {
			codexEgressWriteCompleted(w, region)
			return
		}
		codexEgressWriteOverloaded(w)
	}))
	defer pool.Close()
	poolURL, _ := url.Parse(pool.URL)
	var fraCalls, tyoCalls atomic.Int32
	fra := codexEgressTestProxy(t, "fra", &fraCalls)
	tyo := codexEgressTestProxy(t, "tyo", &tyoCalls)
	proxy := httptest.NewServer(codexEgressServer(t, poolURL, []*url.URL{fra, tyo}, 1).Handler())
	defer proxy.Close()

	for index := range 12 {
		status, body := codexEgressPost(t, proxy.URL, fmt.Sprintf("session-cool-%d", index))
		if status != http.StatusOK || !strings.Contains(body, "served-from-tyo") {
			t.Fatalf("session %d: status=%d body=%s, want the Tokyo stream", index, status, body)
		}
	}
	if fraCalls.Load() != 1 {
		t.Fatalf("fra calls=%d, want exactly the one that marked it cooling", fraCalls.Load())
	}
	if tyoCalls.Load() != 12 {
		t.Fatalf("tyo calls=%d, want 12", tyoCalls.Load())
	}
}
