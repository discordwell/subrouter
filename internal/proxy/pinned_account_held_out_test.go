package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A pin on an account inside its owner's holdout is answered once and
// finally (PATCHES section 89). Before, it left as the no-account 503, and a
// client set to wait hours for a daemon that is gone asked again for as long.

// heldOutUpstream is a Claude upstream that answers every request and records
// the token each one carried.
func heldOutUpstream(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var tokens []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1"}`)
	}))
	t.Cleanup(upstream.Close)
	return upstream, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), tokens...)
	}
}

// A session lease names its account in the same header, but it is not the
// caller's pin: its client recovers by leasing again, and a final answer would
// tell it never to try. As for a dead credential (PATCHES section 28), the
// gate is the caller's own selector.
func TestLeasedRequestOnAHeldOutAccountStaysRetryable(t *testing.T) {
	server, _, _ := holdoutFixture(t, 0.04)
	upstream, _ := heldOutUpstream(t)
	server.ClaudeUpstream = mustURL(t, upstream.URL)
	server.sessionLeases = newSessionLeaseStore()
	server.MaxBodyBytes = 1 << 20
	lease, err := server.sessionLeases.put(sessionLease{
		ScopeKey:   "scope-held-lease",
		SessionKey: "leased-session",
		Agent:      "claude",
		Provider:   accounts.ProviderClaude,
		AccountID:  "held",
		AuthMode:   accounts.AuthModeOAuth,
		Model:      "claude-sonnet-4-5",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-5"}`))
	req.RemoteAddr, req.Host = "127.0.0.1:5000", "127.0.0.1:31415"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Lease", lease.Token)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, req)

	if response.Code != http.StatusServiceUnavailable || response.Header().Get("X-Should-Retry") != "" {
		t.Fatalf("status = %d, X-Should-Retry = %q, want the retryable 503 the lease layer recovers from; body = %s",
			response.Code, response.Header().Get("X-Should-Retry"), response.Body.String())
	}
}
