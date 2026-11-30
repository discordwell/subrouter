package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// PATCHES §126: Claude Code running on a profile's config directory rotates
// the login in the profile's file. The daemon's next turn sends the access
// token Claude Code wrote, without a refresh of its own: after a rotation it
// saw nothing of, and after one that killed the token a turn was using.
func TestTheDaemonServesTheLoginClaudeCodeRotated(t *testing.T) {
	isolateFromSecurityBinary(t)
	ref := uncheckedCredentialPoolOf(t, "a")
	configDir := ref.claudeStore.ClaudeConfigDir("a")
	var tokenPosts atomic.Int32
	ref.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/oauth/token") {
			tokenPosts.Add(1)
			return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(uncheckedUsageBody))}, nil
	})}
	rotate := func(access, refresh string) {
		body := `{"claudeAiOauth":{"accessToken":"` + access + `","refreshToken":"` + refresh + `","expiresAt":` +
			strconv.FormatInt(time.Now().Add(8*time.Hour).UnixMilli(), 10) + `,"scopes":["user:inference"],"subscriptionType":"max"}}`
		tmp := filepath.Join(configDir, ".credentials.json.tmp")
		if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(configDir, ".credentials.json")); err != nil {
			t.Fatal(err)
		}
	}

	// The provider kills an access token the moment its chain rotates.
	var mu sync.Mutex
	var served []string
	dead := map[string]bool{}
	var duringTurn func(token string)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		served = append(served, token)
		hook := duringTurn
		mu.Unlock()
		if hook != nil {
			hook(token)
		}
		mu.Lock()
		refused := dead[token]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if refused {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"OAuth token has expired"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg","type":"message","content":[],"stop_reason":"end_turn"}`)
	}))
	defer upstream.Close()
	sessions, active := warmClaudeSession(t, "a")
	server := Server{
		ClaudeUpstream: mustURL(t, upstream.URL),
		AccountRef:     ref,
		Sessions:       sessions,
		ActiveSessions: active,
		SchedulerRef:   healthyClaudeScheduler("a"),
		UsageScoreTTL:  time.Hour,
		MaxBodyBytes:   1 << 20,
	}
	server.SchedulerRef.SetUpdatedAt(time.Now())
	last := func() string {
		mu.Lock()
		defer mu.Unlock()
		return served[len(served)-1]
	}

	if response := postClaudeTurn(t, server.Handler(), "s1"); response.StatusCode != http.StatusOK || last() != "tok-a" {
		t.Fatalf("first turn: %d on %q, want 200 on tok-a", response.StatusCode, last())
	}

	// Claude Code refreshes between turns.
	rotate("cc-access-1", "cc-refresh-1")
	mu.Lock()
	dead["tok-a"] = true
	mu.Unlock()
	if response := postClaudeTurn(t, server.Handler(), "s1"); response.StatusCode != http.StatusOK || last() != "cc-access-1" {
		t.Fatalf("turn after Claude Code rotated: %d on %q, want 200 on cc-access-1", response.StatusCode, last())
	}

	// Claude Code refreshes while a turn is in flight: that turn's token dies
	// under it, and the turn after it is served on the new one.
	mu.Lock()
	duringTurn = func(token string) {
		if token != "cc-access-1" {
			return
		}
		rotate("cc-access-2", "cc-refresh-2")
		mu.Lock()
		dead["cc-access-1"] = true
		mu.Unlock()
	}
	mu.Unlock()
	postClaudeTurn(t, server.Handler(), "s1")
	mu.Lock()
	duringTurn = nil
	mu.Unlock()
	if response := postClaudeTurn(t, server.Handler(), "s1"); response.StatusCode != http.StatusOK || last() != "cc-access-2" {
		t.Fatalf("turn after a 401 from Claude Code's rotation: %d on %q, want 200 on cc-access-2 (served %v)", response.StatusCode, last(), served)
	}
	if n := tokenPosts.Load(); n != 0 {
		t.Fatalf("the daemon posted %d refreshes; Claude Code rotated every time", n)
	}
}
