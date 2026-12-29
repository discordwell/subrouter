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
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// An add for a box of an account that the box already held says "Signed in
// again", as this machine's re-login does (PATCHES §136). The import's reply
// does not say whether the box held it, so the login asks the box's account
// list before the upload.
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
		held []proxy.AccountStatus
		want string
	}{
		{"add, held under its key", []string{"codex", "add", "fresh@example.com"},
			[]proxy.AccountStatus{{ID: key, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Email: "fresh@example.com"}}, again},
		{"add, held under its email", []string{"codex", "add"},
			[]proxy.AccountStatus{{ID: "fresh@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}}, again},
		{"add, not held", []string{"codex", "add", "fresh@example.com"},
			[]proxy.AccountStatus{{ID: "other@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth}}, added},
		{"add, held as an API key of that name", []string{"codex", "add"},
			[]proxy.AccountStatus{{ID: "fresh@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey}}, added},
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
var listForbidden = []proxy.AccountStatus{{ID: "list-forbidden"}}

// newCodexHoldingServer is a machine whose default server home lists
// held as its accounts and takes any import, and whose `codex login` signs in
// with login. This machine's pool holds login's account too.
func newCodexHoldingServer(t *testing.T, login accounts.CodexAuthFile, held []proxy.AccountStatus) (srRunner, *bytes.Buffer) {
	t.Helper()
	sandboxHostConfig(t)
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	store := accounts.DefaultCodexStore()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: "fresh@example.com", AddedAt: time.Now().UTC().Format(time.RFC3339), Auth: testCodexAuth("fresh@example.com", "acct_local"),
	}); err != nil {
		t.Fatal(err)
	}
	if held == nil {
		held = []proxy.AccountStatus{}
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
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	boxesHere(t, config.Box{Name: "home", Address: server.URL, AdminToken: "t"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "home")
	var out bytes.Buffer
	return srRunner{
		program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out,
		cmd: &recordingSRCommandRunner{loginAuth: login}, client: server.Client(),
	}, &out
}
