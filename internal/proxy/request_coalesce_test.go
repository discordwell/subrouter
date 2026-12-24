package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Key completeness. Every dimension a shared response can depend on must
// change the key. The predecessor of this key (a stored-response cache keyed
// on path alone) replayed page 1 of the plugin catalog to a page-2 request:
// codex re-sent the same continuation cursor forever, 3,598 requests in one
// turn, 15 GB client RSS, kernel panics. Add a dimension to the coalescing
// contract, add it here, or the next omission repeats that.
func TestFlightKeyCoversEveryRequestDimension(t *testing.T) {
	base := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/backend-api/ps/plugins/list?scope=GLOBAL&limit=200", nil)
		r.Header.Set("chatgpt-account-id", "acct-alice")
		r.Header.Set("Authorization", "Bearer alice-token")
		r.Header.Set("chatgpt-user-id", "user-alice")
		return r
	}
	variants := map[string]func(*http.Request){
		"path": func(r *http.Request) { r.URL.Path = "/backend-api/ps/plugins/installed" },
		"query value": func(r *http.Request) {
			r.URL.RawQuery = "scope=GLOBAL&limit=200&pageToken=TOKEN_B"
		},
		"query scope": func(r *http.Request) { r.URL.RawQuery = "scope=WORKSPACE&limit=200" },
		"method":      func(r *http.Request) { r.Method = http.MethodPost },
		"account":     func(r *http.Request) { r.Header.Set("chatgpt-account-id", "acct-bob") },
		"user":        func(r *http.Request) { r.Header.Set("chatgpt-user-id", "user-bob") },
		// Upstream bodies are decoded now (stripClientAcceptEncoding), but
		// the key keeps the client's encoding so a regression there can
		// never hand a waiter bytes it did not offer to decode.
		"accept-encoding": func(r *http.Request) { r.Header.Set("Accept-Encoding", "identity") },
		// The bearer is deliberately not a dimension while account headers are
		// present: tokens rotate per session and the account is what decides
		// which data comes back. It is a dimension only when nothing else
		// identifies the caller (TestFlightKeyTellsCallersWithoutAnAccountApart).
		"bearer without account headers": func(r *http.Request) {
			r.Header.Del("chatgpt-account-id")
			r.Header.Del("chatgpt-user-id")
			r.Header.Set("Authorization", "Bearer bob-token")
		},
	}
	baseKey := flightKey(base())
	for name, mutate := range variants {
		r := base()
		mutate(r)
		if flightKey(r) == baseKey {
			t.Errorf("flightKey ignores %s: two different requests share one flight", name)
		}
	}
}

// Without account headers the credential is all that tells two callers apart:
// they never share an answer.
func TestFlightKeyTellsCallersWithoutAnAccountApart(t *testing.T) {
	key := func(bearer string) string {
		r := httptest.NewRequest(http.MethodGet, "/backend-api/ps/plugins/list", nil)
		r.Header.Set("Authorization", bearer)
		return flightKey(r)
	}
	if key("Bearer a") == key("Bearer b") {
		t.Fatal("anonymous callers with different credentials share a flight")
	}
}
