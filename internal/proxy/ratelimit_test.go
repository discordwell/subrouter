package proxy

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
)

// Whoever reaches the public listener could spend the pooled accounts as fast as he can open connections. It refuses such a flood when
// it is told to, by the token and not by the address, which many people may share. Told to observe it refuses nothing, and the private
// listener, where this machine's own agents come, never does.
func TestThePublicListenerRefusesAFloodWhenAsked(t *testing.T) {
	as := func(headers ...string) func(int) (string, map[string]string) {
		return func(i int) (string, map[string]string) {
			from, all := publicRemote, map[string]string{}
			for n := 0; n < len(headers); n += 2 {
				if value := strings.ReplaceAll(headers[n+1], "#", fmt.Sprint(i)); headers[n] == "from" {
					from = value
				} else {
					all[headers[n]] = value
				}
			}
			return from, all
		}
	}
	for _, row := range []struct {
		name    string
		mode    RateLimitMode
		private bool
		caller  func(i int) (from string, headers map[string]string)
		refuses bool
	}{
		{"public, enforcing", RateLimitEnforce, false, as(), true},
		{"public, observing", RateLimitObserve, false, as(), false},
		{"private", RateLimitEnforce, true, as(), false},
		{"one token from many addresses", RateLimitEnforce, false, as("from", "203.0.113.9:#", "Authorization", "Bearer one"), true},
		{"many tokens from one address", RateLimitEnforce, false, as("Authorization", "Bearer #"), false},
		// Found in review: the administrator's header is read first, so a new junk token beside it must not begin a new count.
		{"one administrator with a new junk token each time", RateLimitEnforce, false, as(adminTokenHeader, "admin", "Authorization", "Bearer #"), true},
	} {
		var logs bytes.Buffer
		server := Server{LocalProxyToken: "spend-token", PublicRateLimit: row.mode, Sessions: newSessionStore(t), Logger: slog.New(slog.NewTextHandler(&logs, nil))}
		listener := server.PublicHandler()
		if row.private {
			listener = server.Handler()
		}
		comesAgain := true
		isRefused := func(i int) bool { // liveness needs no token, so the limiter alone decides
			from, headers := row.caller(i)
			w := roleRequest(listener, http.MethodGet, "/_subrouter/health", from, headers)
			comesAgain = comesAgain && (w.Code != http.StatusTooManyRequests || w.Header().Get(relay.AgainHeader) != "")
			return w.Code == http.StatusTooManyRequests
		}
		refused := false
		for i := range int(publicRateBurst) + 50 {
			refused = isRefused(i) || refused
		}
		if refused != row.refuses {
			t.Errorf("%s: refused = %v, want %v", row.name, refused, row.refuses)
		}
		if !row.refuses {
			continue
		}
		if !comesAgain {
			t.Errorf("%s: the front of another machine is not told to wait and bring the turn again, so its agent reads the refusal", row.name)
		}
		// Nobody has asked him for a token yet, so what he sends is not written down.
		if said := logs.String(); !strings.Contains(said, "public rate limit") || strings.Contains(said, "/_subrouter/health") || strings.Contains(said, "Bearer") {
			t.Errorf("%s: the log says of him:\n%s", row.name, said)
		}
		if time.Sleep(4 * time.Second / publicRatePerSecond); isRefused(0) {
			t.Errorf("%s: a moment later he is still refused", row.name)
		}
	}
}

// A scanner comes from any number of addresses, and what is remembered of each has an end.
func TestIdleBucketsAreEvicted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := newRateLimiter(RateLimitEnforce, nil)
		for i := range 100 {
			limiter.allowAll([]string{fmt.Sprint(i)})
		}
		time.Sleep(publicRateIdleEviction + time.Minute)
		if limiter.allowAll([]string{"fresh"}); len(limiter.buckets) != 1 {
			t.Errorf("%d callers are remembered, of whom one has asked lately", len(limiter.buckets))
		}
	})
}
