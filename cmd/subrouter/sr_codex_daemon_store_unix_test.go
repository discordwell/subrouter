//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// bindDaemonStore binds this machine's daemon, as `sr daemon bind-state`
// does, to the store the CLI writes ("same"), to another store ("another"),
// or writes a binding no reader accepts ("unreadable"). The binding is read
// only when no SUBROUTER_STATE_DIR names the store outright, so a caller
// clears it (defaultStateStore) before it stores anything.
func bindDaemonStore(t *testing.T, store accounts.CodexStore, how string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(os.Getenv("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	switch how {
	case "unreadable":
		if err := os.MkdirAll(store.StoreDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(localServingStoreBindingPath(store), []byte(`{"schema":"bogus"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	case "another":
		home = filepath.Join(home, "candidate-state")
	case "same":
		home = filepath.Join(home, ".subrouter")
	}
	if err := os.MkdirAll(filepath.Join(home, "codex", "accounts"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalServingStoreBinding(t, store, home)
}

// defaultStateStore is the Codex store under HOME, with no
// SUBROUTER_STATE_DIR to name another.
func defaultStateStore(t *testing.T) accounts.CodexStore {
	t.Helper()
	t.Setenv("SUBROUTER_STATE_DIR", "")
	return accounts.DefaultCodexStore()
}

// A switch or an import says the pool stopped serving an account only when
// this machine's daemon serves the store it changed (PATCHES §136). Bound to
// another store, or with a binding it cannot read, the CLI cannot say, and it
// claimed "so the pool no longer serves it" anyway.
func TestCodexSwitchAndImportClaimNothingOfAStoreTheDaemonMayNotServe(t *testing.T) {
	for _, how := range []string{"another", "unreadable", "same"} {
		t.Run("switch, "+how, func(t *testing.T) {
			newCodexSwitchMachine(t)
			store := defaultStateStore(t)
			saveCodexRecord(t, store, "bob@example.com", accounts.CodexOAuthOriginIsolatedServerLogin, testCodexAuth("bob@example.com", "acct_bob"))
			bindDaemonStore(t, store, how)
			out, err := runCodexSwitch(store, "sr", "", "switch", "bob@example.com")
			if err != nil || !strings.Contains(out, "Switched to bob@example.com\n") {
				t.Fatalf("sr switch: %v\n%s", err, out)
			}
			said := strings.Contains(out, "bob@example.com is now your own Codex login (~/.codex), so the pool no longer serves it.")
			if said != (how == "same") {
				t.Fatalf("binding %s: the switch said the pool no longer serves bob = %v:\n%s", how, said, out)
			}
		})
		t.Run("import, "+how, func(t *testing.T) {
			m := newGrammarMachine(t, false)
			store := defaultStateStore(t)
			pool := testCodexAuth("alice@example.com", "acct_alice")
			pool.Tokens.RefreshToken = "pool-chain"
			saveCodexRecord(t, store, "alice@example.com", accounts.CodexOAuthOriginIsolatedServerLogin, pool)
			own := testCodexAuth("alice@example.com", "acct_alice")
			own.Tokens.RefreshToken = "own-chain"
			if err := accounts.WriteActiveCodexAuth(own); err != nil {
				t.Fatal(err)
			}
			bindDaemonStore(t, store, how)
			out, err := m.run("sr", "import")
			if err != nil || !strings.Contains(out, "Updated existing account: alice@example.com\n") {
				t.Fatalf("sr import: %v\n%s", err, out)
			}
			said := strings.Contains(out, "serve")
			if said != (how == "same") {
				t.Fatalf("binding %s: the import spoke of serving = %v:\n%s", how, said, out)
			}
		})
	}
}

// With a binding it cannot read, a re-login of a record the daemon refused
// does not say "now it is": the CLI cannot tell which store the daemon
// serves, so it cannot tell that the daemon now serves this one.
func TestCodexReloginClaimsNothingWhenItCannotTellWhichStoreTheDaemonServes(t *testing.T) {
	m := newGrammarMachine(t, false)
	m.cannedCodexLogin(testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus"))
	store := defaultStateStore(t)
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email: "fresh@example.com", OAuthCredentialOrigin: accounts.CodexOAuthOriginInteractiveImport,
		Auth: testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus"),
	}); err != nil {
		t.Fatal(err)
	}
	bindDaemonStore(t, store, "unreadable")
	out, err := m.run("sr", "codex", "add", "fresh@example.com")
	if err != nil {
		t.Fatalf("sr codex add: %v\n%s", err, out)
	}
	want := "\nSigned in again as fresh@example.com (Plus ($20)): this machine's pool has the new login.\n" +
		"Your own Codex login (~/.codex) was not touched.\nSee it with: sr status\n"
	if !strings.HasSuffix(out, want) {
		t.Fatalf("the re-login with an unreadable binding:\n%s\nwant it to end with:\n%s", out, want)
	}
}
