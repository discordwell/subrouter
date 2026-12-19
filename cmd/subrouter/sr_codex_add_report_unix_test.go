//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// When `sr daemon bind-state` bound this machine's daemon to another account
// store, a Codex add writes a store the daemon does not read. The add says so
// instead of claiming the account serves. A binding to the store the add
// wrote (a supervised daemon on the default state) changes nothing.
func TestCodexAddSaysWhenTheDaemonServesAnotherStore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bound func(home string) string
	}{
		{name: "another store", bound: func(home string) string { return filepath.Join(home, "candidate-state") }},
		{name: "the same store", bound: func(home string) string { return filepath.Join(home, ".subrouter") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrammarMachine(t, false)
			login := testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus")
			m.cannedCodexLogin(login)
			// The binding is read only when no SUBROUTER_STATE_DIR names the
			// store outright. HOME is reached through a symlink, as a macOS
			// temporary directory is, so the store the add writes is named
			// by a path that is not the binding's canonical one.
			t.Setenv("SUBROUTER_STATE_DIR", "")
			link := filepath.Join(t.TempDir(), "home")
			if err := os.Symlink(m.home, link); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", link)
			store := accounts.DefaultCodexStore()
			if err := store.SaveStored(accounts.StoredCodexAccount{
				Email: "fresh@example.com", OAuthCredentialOrigin: accounts.CodexOAuthOriginInteractiveImport,
				Auth: testCodexAuthOnPlan("fresh@example.com", "acct_fresh", "plus"),
			}); err != nil {
				t.Fatal(err)
			}
			stateDir := tc.bound(link)
			if err := os.MkdirAll(filepath.Join(stateDir, "codex", "accounts"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeLocalServingStoreBinding(t, store, stateDir)
			served, err := filepath.EvalSymlinks(filepath.Join(stateDir, "codex", "accounts"))
			if err != nil {
				t.Fatal(err)
			}

			out, err := m.run("sr", "codex", "add", "fresh@example.com")
			if err != nil {
				t.Fatalf("sr codex add: %v\n%s", err, out)
			}
			elsewhere := "This machine's daemon serves another account store (" + served +
				", bound with sr daemon bind-state), so it does not serve this account.\n"
			if tc.name == "the same store" {
				if strings.Contains(out, "daemon serves another account store") ||
					!strings.Contains(out, "It was not serving the pool before, and now it is.\n") {
					t.Fatalf("a binding to the store the add wrote changed the report:\n%s", out)
				}
				return
			}
			want := "\nSigned in again as fresh@example.com (Plus ($20)): this machine's pool has the new login.\n" +
				elsewhere +
				"Your own Codex login (~/.codex) was not touched.\nSee it with: sr status\n"
			if !strings.HasSuffix(out, want) {
				t.Fatalf("the add does not say the daemon serves another store:\n%s\nwant it to end with:\n%s", out, want)
			}
			if strings.Contains(out, "now it is") {
				t.Fatalf("the add claims the account serves:\n%s", out)
			}
		})
	}
}
