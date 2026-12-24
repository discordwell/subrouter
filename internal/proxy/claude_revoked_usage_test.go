package proxy

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	accountpkg "github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

type tokenCountingUsageTransport struct {
	mu    sync.Mutex
	calls map[string]int
}

func (c *tokenCountingUsageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.calls[strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")]++
	c.mu.Unlock()
	return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests",
		Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"type":"error"}`))}, nil
}

func (c *tokenCountingUsageTransport) count(token string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[token]
}

func TestUsageStatusSweepSkipsRevokedClaudeCredentialUntilRelogin(t *testing.T) {
	store := agentclaude.Store{Dir: t.TempDir()}
	expires := time.Now().Add(time.Hour).UnixMilli()
	for name, token := range map[string]string{"revoked": "revoked-token", "healthy": "healthy-token"} {
		if err := store.ImportProfileCredential(name, agentclaude.CredentialInfo{
			AccessToken: token, RefreshToken: token + "-refresh", SubscriptionType: "max", ExpiresAt: expires,
		}); err != nil {
			t.Fatal(err)
		}
	}
	transport := &tokenCountingUsageTransport{calls: map[string]int{}}
	ref := &AccountRef{
		store:       accounts.CodexStore{Dir: t.TempDir()},
		claudeStore: store,
		client:      &http.Client{Transport: transport},
	}
	costs := newClaudeCostStore(filepath.Join(t.TempDir(), "costs.json"))
	costs.markRevoked("revoked", accountpkg.OAuthCredentialVersion("revoked-token", "revoked-token-refresh"))
	costs.loadedAt = time.Time{}
	ref.claudeCosts.Store(costs)

	rows := map[string]AccountUsageStatus{}
	for _, status := range ref.UsageStatusesFresh(context.Background()) {
		rows[status.ID] = status
	}
	if got := transport.count("revoked-token"); got != 0 {
		t.Fatalf("revoked credential polled %d times, want 0", got)
	}
	if transport.count("healthy-token") == 0 {
		t.Fatal("healthy account was not polled")
	}
	revoked := rows["revoked"]
	if revoked.RevokedSince.IsZero() || revoked.UsageThrottled || revoked.Error != "" {
		t.Fatalf("revoked row = %+v, want revoked_since and no throttle/error", revoked)
	}
	if !rows["healthy"].UsageThrottled {
		t.Fatalf("healthy row = %+v, want the 429 still reported as a throttle", rows["healthy"])
	}

	// Re-login writes a new credential; the sweep polls it again.
	if err := store.ImportProfileCredential("revoked", agentclaude.CredentialInfo{
		AccessToken: "relogged-token", RefreshToken: "relogged-refresh", SubscriptionType: "max", ExpiresAt: expires,
	}); err != nil {
		t.Fatal(err)
	}
	for _, status := range ref.UsageStatusesFresh(context.Background()) {
		if status.ID == "revoked" && !status.RevokedSince.IsZero() {
			t.Fatalf("re-logged row still revoked: %+v", status)
		}
	}
	if transport.count("relogged-token") == 0 {
		t.Fatal("re-logged credential was not polled")
	}
}
