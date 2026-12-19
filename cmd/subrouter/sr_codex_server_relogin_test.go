package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A server add or `sr server sync` of an account the server already held
// says "Signed in again", as this machine's re-login does (PATCHES §136). The
// import's reply does not say whether the server held it, so the login asks
// the server's account list before the upload. Both said "Added", although
// sync had just listed the account as on the server.
func TestCodexReloginOnAServerSaysSignedInAgain(t *testing.T) {
	login := testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus")
	key, err := accounts.CodexOAuthIdentifier(login)
	if err != nil {
		t.Fatal(err)
	}
	const again = "\u2713 Signed in again as fresh@example.com (Plus ($20)): server home has the new login.\n" +
		"The new fresh@example.com refresh token is stored on home, not kept as your local active login.\n"
	const added = "\u2713 Added Codex account fresh@example.com (Plus ($20)) to server home.\n"
	for _, tc := range []struct {
		name string
		args []string
		// held is what the server lists before the login.
		held []remoteServerAccount
		want string
	}{
		{"add, held under its key", []string{"codex", "add", "fresh@example.com"},
			[]remoteServerAccount{{ID: key, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Email: "fresh@example.com"}}, again},
		{"add, held under its email", []string{"codex", "add"},
			[]remoteServerAccount{{ID: "fresh@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}}, again},
		{"add, not held", []string{"codex", "add", "fresh@example.com"},
			[]remoteServerAccount{{ID: "other@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}}, added},
		{"add, held as an API key of that name", []string{"codex", "add"},
			[]remoteServerAccount{{ID: "fresh@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey}}, added},
		{"server login, held", []string{"server", "login", "home"},
			[]remoteServerAccount{{ID: key, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}}, again},
		{"sync, held", []string{"server", "sync", "home", "--email", "fresh@example.com", "--yes"},
			[]remoteServerAccount{{ID: "fresh@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Email: "fresh@example.com"}}, again},
		{"sync, not held", []string{"server", "sync", "home", "--yes"}, nil, added},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, out := newCodexHoldingServer(t, login, tc.held)
			if err := runner.run(context.Background(), tc.args); err != nil {
				t.Fatalf("sr %s: %v\n%s", strings.Join(tc.args, " "), err, out)
			}
			if !strings.Contains(out.String(), "\n"+tc.want) {
				t.Fatalf("sr %s:\n%s\nwant the lines:\n%s", strings.Join(tc.args, " "), out, tc.want)
			}
		})
	}

	// A server that does not list its accounts to this entry (an import-only
	// token) is not said to have held the account.
	runner, out := newCodexHoldingServer(t, login, listForbidden)
	if err := runner.run(context.Background(), []string{"codex", "add"}); err != nil {
		t.Fatalf("sr codex add: %v\n%s", err, out)
	}
	if !strings.Contains(out.String(), "\n"+added) {
		t.Fatalf("an add to a server that does not list its accounts:\n%s\nwant:\n%s", out, added)
	}
}

// listForbidden makes newCodexHoldingServer refuse its account list, as a
// server does to a token that may import but not list.
var listForbidden = []remoteServerAccount{{ID: "list-forbidden"}}

// newCodexHoldingServer is a keyed machine whose default server home lists
// held as its accounts and takes any import, and whose `codex login` signs in
// with login. This machine's pool holds login's account too, which
// `sr server sync` reads.
func newCodexHoldingServer(t *testing.T, login accounts.CodexAuthFile, held []remoteServerAccount) (srRunner, *bytes.Buffer) {
	t.Helper()
	sandboxHostConfig(t)
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	resetRemoteGateCache()
	t.Cleanup(resetRemoteGateCache)
	unlockRemoteGateForTest(t)
	store := accounts.DefaultCodexStore()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: "fresh@example.com", AddedAt: time.Now().UTC().Format(time.RFC3339), Auth: testCodexAuth("fresh@example.com", "acct_local"),
	}); err != nil {
		t.Fatal(err)
	}
	if held == nil {
		held = []remoteServerAccount{}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == serverAccountImportPath:
			_, _ = io.WriteString(w, `{"ok":true}`)
		case req.URL.Path == "/_subrouter/accounts" && req.Method == http.MethodGet:
			if len(held) == 1 && held[0].ID == listForbidden[0].ID {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(held)
		case req.URL.Path == "/_subrouter/account-status" && req.Method == http.MethodGet:
			statuses := []remoteServerAccountStatus{}
			for _, account := range held {
				statuses = append(statuses, remoteServerAccountStatus{ID: account.ID, Provider: account.Provider,
					AuthMode: account.AuthMode, Email: account.Email, AuthChecked: true, AuthValid: true})
			}
			_ = json.NewEncoder(w).Encode(statuses)
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	if err := defaultSRServerStore(store).save(srServerFile{
		Default: "home",
		Servers: []srServerConfig{{Name: "home", URL: server.URL, AdminToken: "t"}},
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	return srRunner{
		program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out,
		cmd: &recordingSRCommandRunner{loginAuth: login}, client: server.Client(),
	}, &out
}
