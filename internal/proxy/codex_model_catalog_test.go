package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/selectacct"
)

// Codex asks for its models with a client_version, and only a login gets that list, with the speeds that its plan has. So it
// comes from the account that the client names, or from the one of the pool that Codex itself is signed in to, or else from
// one that all share, and never from a key, though the chat runs on one. It moves no chat. A client that names no version is
// a monitor or an SDK. ChatGPT refuses it with a 400, so a login's list gets one, and a key's is asked as it came.
func TestWhoseModelsCodexIsShown(t *testing.T) {
	const version, none = "?client_version=0.1", "?client_version=" + codexDefaultCatalogClientVersion
	for _, row := range []struct {
		name, query, names string // the account that the client names
		from               string // the workspace of its own login
		without            string // the accounts whose login has ended
		only               string // the accounts that there are, if not all
		want               string // who is asked, and for what. "": nobody, and the client gets a 503
	}{
		{name: "the chat runs on a key", query: version, names: "key", want: "shared /codex/models" + version},
		{name: "it names a login that is not the best", query: version, names: "mate", want: "mate /codex/models" + version},
		{name: "its login is in the pool", query: version, from: "of max", want: "max /codex/models" + version},
		{name: "its workspace has two logins", query: version, from: "of a team", want: "shared /codex/models" + version},
		{name: "one login has an old record and a new one", query: version, from: "of both", want: "codex-owner-1 /codex/models" + version},
		{name: "its account is spent, and the best has it", query: version, from: "of spent", want: "max /codex/models" + version},
		{name: "the shared login has ended", query: version, names: "key", without: "shared", want: "max /codex/models" + version},
		{name: "nobody has asked yet", query: version, only: "max key", want: "max /codex/models" + version},
		{name: "every login has ended", query: version, without: "shared max mate old codex-owner-1 spent"},
		{name: "no version, and a key", names: "key", want: "key /api/v1/models"},
		{name: "no version, and a login", names: "shared", want: "shared /codex/models" + none},
		{name: "an empty version", query: "?client_version=", names: "shared", want: "shared /codex/models" + none},
	} {
		t.Run(row.name, func(t *testing.T) {
			var asked []string
			provider := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				asked = append(asked, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+" "+r.URL.RequestURI())
			}))
			defer provider.Close()
			lives := map[string]string{codexModelCatalogSessionID: "shared", "chat": "key"}
			if row.only != "" {
				delete(lives, codexModelCatalogSessionID)
			}
			var pool []accounts.Account
			var scores []selectacct.Score
			for _, a := range []struct {
				id, workspace string
				left          float64
			}{{"shared", "of a team", 0.5}, {"mate", "of a team", 0.3}, {"max", "of max", 0.6}, {"old", "of both", 0.3}, {"codex-owner-1", "of both", 0.3}, {"spent", "of spent", 0}} {
				if row.only != "" && !strings.Contains(row.only, a.id) {
					continue
				}
				pool = append(pool, accounts.Account{ID: a.id, AuthMode: accounts.AuthModeOAuth, Token: a.id, AccountID: a.workspace})
				scores = append(scores, selectacct.Score{AccountID: a.id, Headroom: a.left, ShortHeadroom: a.left})
			}
			pool = append(pool, accounts.Account{ID: "key", AuthMode: accounts.AuthModeAPIKey, Token: "key"})
			scores = append(scores, selectacct.Score{AccountID: "key", Headroom: 0.99, ShortHeadroom: 0.99})
			store := newSessionStore(t)
			for session, on := range lives {
				if _, err := store.Put("codex", session, on, ""); err != nil {
					t.Fatal(err)
				}
			}
			r, client := requestFromHere(http.MethodGet, "/v1/models"+row.query, nil), httptest.NewRecorder()
			for name, value := range map[string]string{"Agent": "codex", "Session": "chat", "Model": "gpt-5.6-sol", "Account-ID": row.names} {
				if value != "" {
					r.Header.Set("X-Subrouter-"+name, value)
				}
			}
			r.Header.Set("ChatGPT-Account-ID", row.from)
			Server{CodexUpstream: mustURL(t, provider.URL+"/codex"), APIUpstream: mustURL(t, provider.URL+"/api"), Accounts: pool, Sessions: store,
				Scheduler: selectacct.NewScheduler(scores),
				RefreshAccountFn: func(_ context.Context, a accounts.Account) (accounts.Account, error) {
					if slices.Contains(strings.Fields(row.without), a.ID) {
						return a, &accounts.CodexStoredRefreshFailureError{Failure: accounts.CodexRefreshFailure{StatusCode: 401, ProviderCode: "refresh_token_reused"}}
					}
					return a, nil
				}}.Handler().ServeHTTP(client, r)
			if got := strings.Join(asked, ", "); got != row.want || (client.Code == http.StatusOK) != (row.want != "") || row.want == "" && client.Code != http.StatusServiceUnavailable {
				t.Errorf("%d from %q, want %q: %s", client.Code, got, row.want, client.Body)
			}
			for session, on := range lives {
				if is, _ := store.Get("codex", session); is.AccountID != on {
					t.Errorf("%s moved to %q", session, is.AccountID)
				}
			}
			if counts := store.CountByAccount(); len(counts) != len(lives) {
				t.Errorf("the list has placed a chat: %v", counts)
			}
		})
	}
}

// Where accounts are lent, the list needs a login too: the broker is told so, and not which account the chat has or which
// model it asks. A lease of a key does not open it.
func TestALentAccountShowsItsModelsOnlyByLogin(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Header.Get("Authorization"))
	}))
	defer provider.Close()
	at := mustURL(t, provider.URL)
	ask := func(server Server, header ...string) string {
		server.CodexUpstream, server.APIUpstream = at, at
		r, client := requestFromHere(http.MethodGet, "/v1/models?client_version=0.1", nil), httptest.NewRecorder()
		for i := 0; i < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		server.Handler().ServeHTTP(client, r)
		return http.StatusText(client.Code) + " " + client.Body.String()
	}
	lends := &fakeCredentialBroker{leaseInputs: make(chan broker.LeaseRequest, 1), reports: make(chan broker.LeaseOutcome, 1),
		lease: broker.Lease{ID: "lease", ExpiresAt: time.Now().Add(5 * time.Minute),
			Account: account.Account{ID: "lent", Provider: account.ProviderCodex, AuthMode: account.AuthModeOAuth, Token: "lent"}}}
	got := ask(Server{CredentialBroker: lends}, "X-Subrouter-Agent", "codex", "X-Subrouter-Session", "chat", "X-Subrouter-Account-ID", "key", "X-Subrouter-Model", "gpt-5.6-sol")
	if in := <-lends.leaseInputs; got != "OK Bearer lent" || in.RequiredAuthMode != account.AuthModeOAuth || in.PreferAccountID != "" || in.Model != "" || in.SessionID == "chat" {
		t.Errorf("the client gets %s, and the broker is asked for %+v", got, in)
	}
	for mode, want := range map[accounts.AuthMode]string{accounts.AuthModeOAuth: "OK Bearer lent", accounts.AuthModeAPIKey: "Forbidden "} {
		leases := newSessionLeaseStore()
		lease, err := leases.put(sessionLease{ScopeKey: "s", SessionKey: "chat", Agent: "codex", Provider: accounts.ProviderCodex, AccountID: "a", AuthMode: mode, Model: "gpt-5.6-sol"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := ask(Server{sessionLeases: leases, RequireSessionLease: true, Sessions: newSessionStore(t), Scheduler: selectacct.NewScheduler(nil),
			Accounts: []accounts.Account{{ID: "a", Provider: accounts.ProviderCodex, AuthMode: mode, Token: "lent"}}}, "Authorization", "Bearer "+lease.Token)
		if !strings.HasPrefix(got, want) {
			t.Errorf("a lease of a %s: %s, want %s", mode, got, want)
		}
	}
}
