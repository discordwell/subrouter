package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A Codex add says what happened (PATCHES §136): which account, on which
// plan, in which pool, whether the person's own ~/.codex login was touched,
// and where to look. It used to print "Added account: <name>" and "Local
// Codex auth was left unchanged.", which named neither the pool nor the plan.
func TestCodexAddSaysWhereTheAccountWent(t *testing.T) {
	m := newGrammarMachine(t, false)
	m.cannedCodexLogin(testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus"))
	out, err := m.run("sr", "codex", "add", "fresh@example.com")
	if err != nil {
		t.Fatalf("sr codex add: %v\n%s", err, out)
	}
	want := "\nAdded Codex account fresh@example.com (Plus ($20)) to this machine's pool.\n" +
		"Your own Codex login (~/.codex) was not touched.\n" +
		"See it with: sr status\n"
	if !strings.HasSuffix(out, want) {
		t.Fatalf("the add does not end with what it did:\n%s\nwant it to end with:\n%s", out, want)
	}
	for _, never := range []string{"Local Codex auth", "codex-owner-", "It was not serving"} {
		if strings.Contains(out, never) {
			t.Errorf("the add says %q:\n%s", never, out)
		}
	}

	// A plan the login does not carry is left out, not printed empty; the
	// next step names the program typed.
	m = newGrammarMachine(t, false)
	out, err = m.run("subrouter", "add", "codex")
	if err != nil {
		t.Fatalf("subrouter add codex: %v\n%s", err, out)
	}
	if !strings.Contains(out, "\nAdded Codex account fresh@example.com to this machine's pool.\n") ||
		!strings.HasSuffix(out, "See it with: subrouter status\n") {
		t.Fatalf("an add with no plan claim, under subrouter:\n%s", out)
	}
}

// Signing in again as an account this machine's pool already stores says so,
// and when the stored record was one the daemon refused to serve (it was the
// person's own login, or older than isolated logins, or shared ~/.codex's
// refresh-token chain), it says the add fixed that.
func TestCodexReloginSaysWhetherTheAccountNowServes(t *testing.T) {
	login := testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus")
	key, err := accounts.CodexOAuthIdentifier(login)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		origin      accounts.CodexOAuthCredentialOrigin
		sharesCodex bool
		wasServing  bool
	}{
		{name: "isolated login", origin: accounts.CodexOAuthOriginIsolatedServerLogin, wasServing: true},
		{name: "attested", origin: accounts.CodexOAuthOriginServerAttested, wasServing: true},
		{name: "own login imported", origin: accounts.CodexOAuthOriginInteractiveImport},
		{name: "legacy", origin: ""},
		{name: "shares ~/.codex", origin: accounts.CodexOAuthOriginIsolatedServerLogin, sharesCodex: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrammarMachine(t, false)
			m.cannedCodexLogin(login)
			stored := testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus")
			stored.Tokens.RefreshToken = "old-chain"
			store := accounts.DefaultCodexStore()
			if err := store.SaveStored(accounts.StoredCodexAccount{
				Email: key, AddedAt: time.Now().UTC().Format(time.RFC3339),
				OAuthCredentialOrigin: tc.origin, Auth: stored,
			}); err != nil {
				t.Fatal(err)
			}
			if tc.sharesCodex {
				if err := accounts.WriteActiveCodexAuth(stored); err != nil {
					t.Fatal(err)
				}
			}
			out, err := m.run("sr", "codex", "add", "fresh@example.com")
			if err != nil {
				t.Fatalf("sr codex add: %v\n%s", err, out)
			}
			want := "\nSigned in again as fresh@example.com (Plus ($20)): this machine's pool has the new login.\n"
			if !tc.wasServing {
				want += "It was not serving the pool before, and now it is.\n"
			}
			want += "Your own Codex login (~/.codex) was not touched.\nSee it with: sr status\n"
			if !strings.HasSuffix(out, want) {
				t.Fatalf("the re-login does not end with what it did:\n%s\nwant it to end with:\n%s", out, want)
			}
			if strings.Contains(out, key) {
				t.Fatalf("the re-login names the stored key %s:\n%s", key, out)
			}
			// "now it is" is the daemon's own isolation test, read back.
			targets, err := codexIsolationTargets(store)
			if err != nil || len(targets) != 0 {
				t.Fatalf("after the re-login the record still needs isolation: %d targets, %v", len(targets), err)
			}
		})
	}
}

// A Codex add to a server says it in the upload's own outcome line, keeps the
// line about where the refresh token lives, and drops the "Stored as" line
// whose plan the first line now carries.
func TestCodexAddToAServerSaysWhereTheAccountWent(t *testing.T) {
	runner, fake, box := newCodexBoxMachine(t, "fresh@example.com")
	fake.loginAuth = testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus")
	if err := runner.run(context.Background(), []string{"codex", "add", "fresh@example.com"}); err != nil {
		t.Fatalf("sr codex add on a server: %v\n%s", err, runner.out)
	}
	if !box.imported() {
		t.Fatal("nothing was uploaded")
	}
	out := runner.out.(interface{ String() string }).String()
	want := "\n\u2713 Added Codex account fresh@example.com (Plus ($20)) to server home.\n" +
		"The new fresh@example.com refresh token is stored on home, not kept as your local active login.\n" +
		"Your own Codex login (~/.codex) was not touched.\n" +
		"See it with: sr status\n"
	if !strings.HasSuffix(out, want) {
		t.Fatalf("the server add does not end with what it did:\n%s\nwant it to end with:\n%s", out, want)
	}
	for _, never := range []string{"Stored as", "Uploaded fresh@example.com", "Local Codex auth", "this machine's pool"} {
		if strings.Contains(out, never) {
			t.Errorf("the server add says %q:\n%s", never, out)
		}
	}
}

// cannedCodexLogin is the credential the stub `codex login` writes.
func (m *grammarMachine) cannedCodexLogin(auth accounts.CodexAuthFile) {
	m.t.Helper()
	body, err := json.Marshal(auth)
	if err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.home, "canned-codex-auth.json"), body, 0o600); err != nil {
		m.t.Fatal(err)
	}
}

// testCodexAuthOnPlan is testCodexAuth whose ID token carries a plan claim.
func testCodexAuthOnPlan(email, accountID, plan string) accounts.CodexAuthFile {
	auth := testCodexAuth(email, accountID)
	auth.Tokens.IDToken = testJWT(map[string]any{
		"exp":   time.Now().Add(time.Hour).Unix(),
		"email": email,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id": "user:" + email, "chatgpt_account_id": accountID, "chatgpt_plan_type": plan,
		},
	})
	return auth
}
