package proxy

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Whoever reaches the public listener could spend the pooled accounts as fast as
// he can open connections. It refuses such a flood when it is told to, and says so
// in the log. Told to observe it refuses nothing, and the private listener, where
// this machine's own agents come, never does.
func TestThePublicListenerRefusesAFloodWhenAsked(t *testing.T) {
	for _, row := range []struct {
		name    string
		mode    RateLimitMode
		private bool
		refuses bool
	}{
		{"public, enforcing", RateLimitEnforce, false, true},
		{"public, observing", RateLimitObserve, false, false},
		{"private", RateLimitEnforce, true, false},
	} {
		var logs bytes.Buffer
		server := Server{LocalProxyToken: "spend-token", PublicRateLimit: row.mode, Sessions: newSessionStore(t),
			Logger: slog.New(slog.NewTextHandler(&logs, nil))}
		listener, from := server.PublicHandler(), "203.0.113.9:5555"
		if row.private {
			listener, from = server.Handler(), "127.0.0.1:5555"
		}
		refused := false
		for range int(publicRateBurst) + 50 {
			// Liveness needs no token, so the limiter alone decides.
			request := httptest.NewRequest(http.MethodGet, "/_subrouter/health", nil)
			request.RemoteAddr = from
			answer := httptest.NewRecorder()
			listener.ServeHTTP(answer, request)
			refused = refused || answer.Code == http.StatusTooManyRequests
		}
		if refused != row.refuses {
			t.Errorf("%s: refused = %v, want %v", row.name, refused, row.refuses)
		}
		// Nobody has asked him for a token yet, so what he sends is not written down.
		if said := logs.String(); row.refuses && (!strings.Contains(said, "203.0.113.9") || strings.Contains(said, "/_subrouter/health")) {
			t.Errorf("%s: the log says of him:\n%s", row.name, said)
		}
	}
}

func limiterFor(t *testing.T) (*rateLimiter, *time.Time) {
	t.Helper()
	clock := time.Now()
	limiter := newRateLimiter(RateLimitEnforce, nil)
	limiter.now = func() time.Time { return clock }
	return limiter, &clock
}

// Whoever has used up his burst is let in again a second later, and nobody else
// is refused for him.
func TestABurstLocksOutNobodyForGood(t *testing.T) {
	limiter, clock := limiterFor(t)
	for limiter.allow("t:busy") {
	}
	if !limiter.allow("t:quiet") {
		t.Error("another caller is refused for the first one's burst")
	}
	*clock = clock.Add(time.Second)
	if !limiter.allow("t:busy") {
		t.Error("a second later the first one is still refused")
	}
}

// The token is the principal; the address is only a fallback. Keying primarily
// on IP would let one laptop exhaust a bucket shared by everyone behind a NAT.
func TestRatePrincipalPrefersTheTokenOverTheAddress(t *testing.T) {
	withToken := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	withToken.RemoteAddr = "203.0.113.9:5555"
	withToken.Header.Set("Authorization", "Bearer secret-value")

	key, kind := ratePrincipal(withToken)
	if kind != "token" {
		t.Fatalf("principal kind = %q, want token", kind)
	}
	if strings.Contains(key, "secret-value") {
		t.Fatalf("the raw bearer is in the bucket key (%q); a heap dump or a log line would "+
			"leak a live credential", key)
	}

	sameTokenDifferentHost := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	sameTokenDifferentHost.RemoteAddr = "198.51.100.4:5555"
	sameTokenDifferentHost.Header.Set("Authorization", "Bearer secret-value")
	if otherKey, _ := ratePrincipal(sameTokenDifferentHost); otherKey != key {
		t.Error("one token from two addresses got two buckets; the limit is per-connection " +
			"rather than per-principal")
	}

	anonymous := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	anonymous.RemoteAddr = "203.0.113.9:5555"
	if _, kind := ratePrincipal(anonymous); kind != "addr" {
		t.Errorf("credential-free request keyed as %q, want the address fallback", kind)
	}
}

// Buckets must not accumulate forever on a public endpoint, where the set of
// source addresses is unbounded.
func TestIdleBucketsAreEvicted(t *testing.T) {
	limiter, clock := limiterFor(t)
	for i := 0; i < 100; i++ {
		limiter.allow(string(rune('a'+i%26)) + string(rune('0'+i/26)))
	}
	before := len(limiter.buckets)

	*clock = clock.Add(publicRateIdleEviction + time.Minute)
	limiter.allow("t:fresh")

	if len(limiter.buckets) >= before {
		t.Fatalf("buckets grew from %d to %d after the idle window; the map is unbounded on a "+
			"public endpoint", before, len(limiter.buckets))
	}
}
