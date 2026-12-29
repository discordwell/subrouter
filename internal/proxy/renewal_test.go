package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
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

// The provider ends the old pass the moment it gives out the new one, also for a
// turn that went out before. On 2026-12-26 such a turn was still sending 27 MB:
// its chat went to another account, away from its cache.
func TestATurnWhoseLoginIsRenewedOnTheWayStaysOnItsAccount(t *testing.T) {
	for name, underWay := range map[string]bool{"renewed": false, "being renewed": true} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			store := agentclaude.Store{Dir: filepath.Join(t.TempDir(), "claude")}
			login := func(id, access, refresh string, ends time.Time) {
				t.Helper()
				if err := store.ImportProfileCredential(id, agentclaude.CredentialInfo{AccessToken: access, RefreshToken: refresh, ExpiresAt: ends.UnixMilli()}); err != nil {
					t.Error(err)
				}
			}
			later := time.Now().Add(time.Hour)
			login("one", "old", "first", later)
			login("two", "other", "second", later)
			pool, err := store.ListAccounts(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, pool, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				time.Sleep(200 * time.Millisecond)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"new","refresh_token":"next","expires_in":3600}`))}, nil
			})})
			ref.claudeStore = store
			var mu sync.Mutex
			var asked []string
			renewing := make(chan struct{})
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				pass := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				mu.Lock()
				asked = append(asked, pass)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if pass != "old" {
					_, _ = io.WriteString(w, `{"id":"msg","type":"message"}`)
					return
				}
				if underWay {
					login("one", "old", "first", time.UnixMilli(1))
					go func() {
						defer close(renewing)
						_, _ = ref.Refresh(context.Background(), ref.credentialSnapshot(accounts.ProviderClaude, "one"))
					}()
					time.Sleep(50 * time.Millisecond)
				} else {
					login("one", "new", "next", later)
					close(renewing)
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, anthropicRevokedBodyWithID)
			}))
			defer provider.Close()
			sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sessions.Put("claude", "chat", "one", ""); err != nil {
				t.Fatal(err)
			}
			server := Server{ClaudeUpstream: mustURL(t, provider.URL), Sessions: sessions, MaxBodyBytes: 1 << 20, AccountRef: ref,
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
					{AccountID: "one", Provider: accounts.ProviderClaude, Headroom: 0.5, ShortHeadroom: 1},
					{AccountID: "two", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
				}))}
			daemon := httptest.NewServer(server.Handler())
			defer daemon.Close()
			for turn := 1; turn <= 2; turn++ {
				request, _ := http.NewRequest(http.MethodPost, daemon.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5","messages":[]}`))
				request.Header.Set("X-Subrouter-Agent", "claude")
				request.Header.Set("X-Subrouter-Session", "chat")
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
				if response.StatusCode != http.StatusOK {
					t.Errorf("turn %d got %d", turn, response.StatusCode)
				}
			}
			<-renewing
			mu.Lock()
			defer mu.Unlock()
			if got := strings.Join(asked, " "); got != "old new new" {
				t.Errorf("the provider was asked with %q, want the old pass once and then the new one", got)
			}
			if _, ended := claudeRevokedSince(ref.claudeCostStore().snapshot(), "one", server.claudeCredentialIdentity("one")); ended {
				t.Error("the renewed login counts as ended")
			}
		})
	}
}
