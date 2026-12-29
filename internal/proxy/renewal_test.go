package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// claudeLogins is a store on disk with these logins, each a name, a pass, a refresh token and when it ends, and the daemon's list of
// them. tokens answers a renewal.
func claudeLogins(t *testing.T, tokens roundTripFunc, logins ...[3]string) (agentclaude.Store, *AccountRef) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	store := agentclaude.Store{Dir: filepath.Join(t.TempDir(), "claude")}
	for _, login := range logins {
		keepsLogin(t, store, login, time.Now().Add(time.Hour))
	}
	pool, err := store.ListAccounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, pool, &http.Client{Transport: tokens})
	ref.claudeStore = store
	return store, ref
}

func keepsLogin(t *testing.T, store agentclaude.Store, login [3]string, ends time.Time) {
	t.Helper()
	if err := store.ImportProfileCredential(login[0], agentclaude.CredentialInfo{AccessToken: login[1], RefreshToken: login[2], ExpiresAt: ends.UnixMilli()}); err != nil {
		t.Error(err)
	}
}

func newPass(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"new","refresh_token":"next","expires_in":3600}`))}, nil
}

// A daemon that stops waits for a renewal under way, though the turn that asked
// for it has left. The story a-login-is-kept-though-its-asker-left has the rest.
func TestARenewalOutlivesTheTurnThatAskedForIt(t *testing.T) {
	store, ref := claudeLogins(t, func(r *http.Request) (*http.Response, error) {
		select {
		case <-time.After(20 * time.Second):
			return newPass(r)
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}, [3]string{"a", "old", "spent"})
	synctest.Test(t, func(t *testing.T) {
		keepsLogin(t, store, [3]string{"a", "old", "spent"}, time.UnixMilli(1))
		ctx, leave := context.WithTimeout(t.Context(), time.Second)
		defer leave()
		daemon := NewLifecycle()
		_, _ = ref.refreshIn(ctx, daemon, ref.credentialSnapshot(accounts.ProviderClaude, "a"))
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
			store, ref := claudeLogins(t, func(r *http.Request) (*http.Response, error) { time.Sleep(200 * time.Millisecond); return newPass(r) },
				[3]string{"one", "old", "first"}, [3]string{"two", "other", "second"})
			var asked []string
			renewed := make(chan struct{})
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if asked = append(asked, bearerToken(r.Header.Get("Authorization"))); asked[len(asked)-1] != "old" {
					return
				}
				if underWay {
					keepsLogin(t, store, [3]string{"one", "old", "first"}, time.UnixMilli(1))
					go func() {
						defer close(renewed)
						_, _ = ref.Refresh(context.Background(), ref.credentialSnapshot(accounts.ProviderClaude, "one"))
					}()
					time.Sleep(50 * time.Millisecond)
				} else {
					keepsLogin(t, store, [3]string{"one", "new", "next"}, time.Now().Add(time.Hour))
					close(renewed)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, anthropicRevokedBodyWithID)
			}))
			defer provider.Close()
			server := Server{ClaudeUpstream: mustURL(t, provider.URL), Sessions: newSessionStore(t), MaxBodyBytes: 1 << 20, AccountRef: ref,
				SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
					{AccountID: "one", Provider: accounts.ProviderClaude, Headroom: 0.5, ShortHeadroom: 1},
					{AccountID: "two", Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
				}))}
			if _, err := server.Sessions.Put("claude", "chat", "one", ""); err != nil {
				t.Fatal(err)
			}
			daemon := server.Handler()
			for turn := range 2 {
				r := requestFromHere(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-5","messages":[]}`))
				r.Header = http.Header{"X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {"chat"}}
				w := httptest.NewRecorder()
				if daemon.ServeHTTP(w, r); w.Code != http.StatusOK {
					t.Errorf("turn %d got %d", turn, w.Code)
				}
			}
			<-renewed
			if got := strings.Join(asked, " "); got != "old new new" {
				t.Errorf("the provider was asked with %q, want the old pass once and then the new one", got)
			}
			if dead := server.AccountRef.claudeCostStore().refusals(); len(dead) != 0 {
				t.Errorf("%+v count as ended", dead)
			}
		})
	}
}
