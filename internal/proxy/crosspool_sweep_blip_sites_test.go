package proxy

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// A login that could not be renewed for a moment is not a login that ended: the page says that nobody could look at it (sweep_cut),
// and another box keeps its chats. The reading renews at three places, each with this rule in code of its own: here are Codex and the
// other providers, Kimi and Grok among them, and TestUncheckedCredentialReadPublishesACutNotADeadAccount has Claude. A daemon that has
// just started has no older row to show, so what is read is what the box sees.
func TestALoginThatCouldNotBeRenewedForAMomentIsNoDeadOne(t *testing.T) {
	codex := func(status int) func(*testing.T) *AccountRef {
		return func(t *testing.T) *AccountRef {
			t.Setenv("HOME", t.TempDir())
			store := accounts.CodexStore{Dir: t.TempDir()}
			if err := store.SaveStored(proxyStoredOAuthAccount("codex@example.com", "stale", time.Now().Add(-time.Hour))); err != nil {
				t.Fatal(err)
			}
			return NewAccountRef(store, storedPoolAccounts(t, store), &http.Client{Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "auth.openai.com" {
					t.Errorf("without a login the reading went on to %s", r.URL)
				}
				return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"error":"upstream"}`)), Request: r}, nil
			})})
		}
	}
	grok := func(refusal error) func(*testing.T) *AccountRef {
		return func(t *testing.T) *AccountRef {
			account := accounts.Account{ID: "src-1", Provider: accounts.ProviderGrok, AuthMode: accounts.AuthModeOAuth, Token: "access"}
			return &AccountRef{
				accounts: []accounts.Account{account}, store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: agentclaude.Store{Dir: t.TempDir()}, client: http.DefaultClient,
				oauthSources: []OAuthAccountSource{&stubOAuthSource{provider: accounts.ProviderGrok, listed: []accounts.Account{account}, err: refusal}},
			}
		}
	}
	for name, c := range map[string]struct {
		daemon func(*testing.T) *AccountRef
		dead   bool
	}{
		"OpenAI answers 503":           {codex(http.StatusServiceUnavailable), false},
		"OpenAI answers 429":           {codex(http.StatusTooManyRequests), false},
		"OpenAI refuses it":            {codex(http.StatusUnauthorized), true},
		"Grok answers 503":             {grok(errors.New("Grok OAuth refresh failed: 503 Service Unavailable (error=)")), false},
		"the connection to Grok broke": {grok(&url.Error{Op: "Post", URL: "https://oauth2.example/token", Err: errors.New("read: connection reset by peer")}), false},
		"Grok refuses it":              {grok(errors.New("Grok OAuth refresh failed: 400 Bad Request (error=invalid_grant)")), true},
	} {
		t.Run(name, func(t *testing.T) {
			rows := c.daemon(t).UsageStatuses(t.Context())
			if len(rows) != 1 || rows[0].Error == "" || rows[0].SweepCut == c.dead || rows[0].AuthChecked != c.dead || rows[0].AuthValid {
				t.Errorf("the page says %+v", rows)
			}
		})
	}
}
