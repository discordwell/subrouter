package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// slowTokens is a provider that spends a refresh token at once and answers with
// its successor after 20 seconds.
type slowTokens struct {
	mu        sync.Mutex
	presented []string
	answer    map[string]any
}

func (p *slowTokens) RoundTrip(r *http.Request) (*http.Response, error) {
	var asked map[string]string
	if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.presented = append(p.presented, asked["refresh_token"])
	p.mu.Unlock()
	select {
	case <-time.After(20 * time.Second):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	body, err := json.Marshal(p.answer)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}, err
}

// A daemon that stops waits for a renewal under way, though the turn that asked
// for it has left. The story a-login-is-kept-though-its-asker-left has the rest.
func TestARenewalOutlivesTheTurnThatAskedForIt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		tokens := &slowTokens{answer: map[string]any{"access_token": "new", "refresh_token": "next", "expires_in": 3600}}
		store := agentclaude.Store{Dir: filepath.Join(t.TempDir(), "claude")}
		if err := store.ImportProfileCredential("a", agentclaude.CredentialInfo{AccessToken: "old", RefreshToken: "spent", ExpiresAt: 1}); err != nil {
			t.Fatal(err)
		}
		pool, err := store.ListAccounts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, pool, &http.Client{Transport: tokens})
		ref.claudeStore = store
		ctx, leave := context.WithTimeout(t.Context(), time.Second)
		defer leave()
		daemon := NewLifecycle()
		_, _ = ref.refreshIn(ctx, daemon, pool[0])
		daemon.BeginShutdown()
		stopped := daemon.WaitBackground(t.Context())
		if saved, err := store.ListAccounts(t.Context()); !stopped || err != nil || len(saved) != 1 || saved[0].Token != "new" {
			t.Errorf("the daemon stopped (%v) with %+v saved: %v", stopped, saved, err)
		}
	})
}
