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

// A turn whose client has left does not wait for the renewal, and does not end
// it either. A daemon that stops waits for it.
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
		start, daemon := time.Now(), NewLifecycle()
		if _, err := ref.refreshIn(ctx, daemon, pool[0]); err == nil || time.Since(start) != time.Second {
			t.Errorf("the turn that left after a second: %v after %v", err, time.Since(start))
		}
		daemon.BeginShutdown()
		if !daemon.WaitBackground(t.Context()) || time.Since(start) < 20*time.Second {
			t.Errorf("the daemon stopped after %v, and the answer comes after 20s", time.Since(start))
		}
		if renewed, err := ref.Refresh(t.Context(), pool[0]); err != nil || renewed.Token != "new" || len(tokens.presented) != 1 {
			t.Errorf("afterwards: %q, %v, presented %d times", renewed.Token, err, len(tokens.presented))
		}
	})
}
