package accounts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// rotatingOAuthServer models the provider's actual refresh semantics: a refresh
// token is single-use, and presenting a consumed one fails with
// refresh_token_reused. That is the behaviour that killed 11 of 12 shared
// accounts in production, so the tests below exercise refresh against it rather
// than against a server that accepts any token forever.
type rotatingOAuthServer struct {
	mu sync.Mutex
	// live is the only refresh token the provider will currently accept.
	live string
	// consumed records every token already exchanged, so reuse is detectable.
	consumed map[string]bool
	// exchanges counts successful rotations.
	exchanges atomic.Int32
	// reuseAttempts counts presentations of an already-consumed token, which is
	// what permanently breaks an account chain.
	reuseAttempts atomic.Int32
	generation    int
}

func newRotatingOAuthServer(initial string) *rotatingOAuthServer {
	return &rotatingOAuthServer{live: initial, consumed: map[string]bool{}}
}

// expiredJWT builds an access token the refresh logic will consider expired, so
// a refresh is always attempted; freshJWT builds one that is still valid.
func testJWT(email string, expiry time.Time) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	claims := fmt.Sprintf(`{"email":%q,"exp":%d}`, email, expiry.Unix())
	return header + "." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
}

func (s *rotatingOAuthServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if payload.RefreshToken != s.live {
			if s.consumed[payload.RefreshToken] {
				s.reuseAttempts.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"refresh_token_reused",` +
					`"message":"Your refresh token has already been used to generate a new access token."}}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"refresh_token_invalidated","message":"unknown token"}}`))
			return
		}
		s.consumed[payload.RefreshToken] = true
		s.generation++
		s.live = fmt.Sprintf("refresh-gen-%d", s.generation)
		s.exchanges.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token":  testJWT("chain@example.com", time.Now().Add(time.Hour)),
			"refresh_token": s.live,
			"id_token":      testJWT("chain@example.com", time.Now().Add(time.Hour)),
		})
	}))
	t.Cleanup(server.Close)
	previous := codexOAuthTokenURL
	codexOAuthTokenURL = server.URL
	t.Cleanup(func() { codexOAuthTokenURL = previous })
	return server
}

func seedChainAccount(t *testing.T, store CodexStore, email, refresh string) {
	t.Helper()
	if err := store.SaveStored(StoredCodexAccount{
		Email:    email,
		Provider: ProviderCodex,
		Auth: CodexAuthFile{Tokens: &CodexTokens{
			// Already expired, so every refresh call actually exchanges.
			AccessToken:  testJWT(email, time.Now().Add(-time.Hour)),
			RefreshToken: refresh,
			IDToken:      testJWT(email, time.Now().Add(time.Hour)),
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

func storedRefreshToken(t *testing.T, store CodexStore, email string) string {
	t.Helper()
	account, ok, err := store.FindStored(email)
	if err != nil || !ok {
		t.Fatalf("account missing after refresh: ok=%v err=%v", ok, err)
	}
	if account.Auth.Tokens == nil {
		t.Fatal("account has no tokens after refresh")
	}
	return account.Auth.Tokens.RefreshToken
}

// The daemon refreshes only when the access token is expired, so a burst of
// scoring passes must collapse into one exchange rather than rotating the chain
// once per caller. The repo covers this with two callers and a stub transport;
// this runs ten against a provider that actually invalidates consumed tokens.
func TestExpiredRefreshHerdCollapsesToOneExchange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	provider := newRotatingOAuthServer("refresh-gen-0")
	provider.start(t)
	store := CodexStore{Dir: t.TempDir()}
	seedChainAccount(t, store, "chain@example.com", "refresh-gen-0")

	account, ok, err := store.FindStored("chain@example.com")
	if err != nil || !ok {
		t.Fatal("seed failed")
	}

	const callers = 10
	var wg sync.WaitGroup
	start := make(chan struct{})
	failures := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, _, refreshErr := store.RefreshStoredIfExpired(
				context.Background(), nil, account,
			); refreshErr != nil {
				failures <- refreshErr
			}
		}()
	}
	close(start)
	wg.Wait()
	close(failures)
	for refreshErr := range failures {
		t.Errorf("caller failed: %v", refreshErr)
	}

	if got := provider.exchanges.Load(); got != 1 {
		t.Errorf("%d expired-path callers caused %d exchanges, want 1", callers, got)
	}
	if got := provider.reuseAttempts.Load(); got != 0 {
		t.Errorf("expired-path burst reused a token %d times", got)
	}
}
