package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The isolation commands name each Codex record the serving daemon refuses
// by its label, the login email, with its reason, never by its stored key or
// a count (PATCHES §87, §136).

// saveOwnerKeyedCodexRecord stores a Codex login under its owner key
// (codex-owner-<hash>), as every add since PATCHES §87 does, so a line that
// names the stored key instead of the label shows it. An account ID under
// eight characters keeps the label the bare email.
func saveOwnerKeyedCodexRecord(t *testing.T, store accounts.CodexStore, email, accountID string, origin accounts.CodexOAuthCredentialOrigin) accounts.StoredCodexAccount {
	t.Helper()
	auth := testCodexAuth(email, accountID)
	key, err := accounts.CodexOAuthIdentifier(auth)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "codex-owner-") {
		t.Fatalf("stored key = %q, want an owner key", key)
	}
	record := accounts.StoredCodexAccount{
		Email: key, AddedAt: time.Now().UTC().Format(time.RFC3339),
		OAuthCredentialOrigin: origin, Auth: auth,
	}
	if err := store.SaveStored(record); err != nil {
		t.Fatal(err)
	}
	return record
}

// assertNamesNoKeyOrToken fails when text carries a record's stored key or
// refresh token.
func assertNamesNoKeyOrToken(t *testing.T, text string, records ...accounts.StoredCodexAccount) {
	t.Helper()
	for _, record := range records {
		if strings.Contains(text, record.Email) {
			t.Errorf("output names the stored key %s:\n%s", record.Email, text)
		}
		if strings.Contains(text, record.Auth.Tokens.RefreshToken) {
			t.Errorf("output carries a refresh token:\n%s", text)
		}
	}
}

// sr doctor gives one failed row per refused record, by its label with its
// reason and the command that fixes it, and the all-at-once row for two or
// more. It used to print "N account(s) need isolated re-login".
func TestDoctorNamesEachCodexAccountTheDaemonDoesNotServe(t *testing.T) {
	isolateCloudConfig(t)
	local := healthServer(t, 200)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", local.URL+"/v1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SUBROUTER_STATE_DIR", "")
	store := accounts.DefaultCodexStore()
	alice := saveOwnerKeyedCodexRecord(t, store, "alice@example.com", "acct-a", "")
	carol := saveOwnerKeyedCodexRecord(t, store, "carol@example.com", "acct-c", accounts.CodexOAuthOriginIsolatedServerLogin)
	doctor := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := runDoctorWith(context.Background(), &fakeController{present: true}, nil, store, &out); err == nil {
			t.Fatalf("doctor passed with a refused Codex account:\n%s", out.String())
		}
		return out.String()
	}
	program := programBase()

	got := doctor()
	want := "FAIL  Codex isolation      alice@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: " + program + " codex add alice@example.com\n"
	if !strings.Contains(got, want) {
		t.Fatalf("doctor output missing %q:\n%s", want, got)
	}
	if strings.Contains(got, "All at once") || strings.Contains(got, "carol@example.com") || strings.Contains(got, "need isolated re-login") {
		t.Fatalf("one refused account, want its row alone:\n%s", got)
	}
	assertNamesNoKeyOrToken(t, got, alice, carol)

	bob := saveOwnerKeyedCodexRecord(t, store, "bob@example.com", "acct-b", accounts.CodexOAuthOriginInteractiveImport)
	if err := accounts.WriteActiveCodexAuth(bob.Auth); err != nil {
		t.Fatal(err)
	}
	got = doctor()
	for _, want := range []string{
		"FAIL  Codex isolation      alice@example.com does not serve the pool: it was stored before isolated logins. Give the pool its own login: " + program + " codex add alice@example.com\n",
		"FAIL  Codex isolation      bob@example.com does not serve the pool: it is your own Codex login (~/.codex). Give the pool its own login: " + program + " codex add bob@example.com\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("doctor output missing %q:\n%s", want, got)
		}
	}
	allAtOnce := "FAIL  Codex isolation      All at once: " + program + " codex migrate-isolation\n"
	if index := strings.Index(got, allAtOnce); index < 0 || index < strings.LastIndex(got, "does not serve the pool") {
		t.Errorf("doctor output wants %q after the account rows:\n%s", allAtOnce, got)
	}
	assertNamesNoKeyOrToken(t, got, alice, bob, carol)
}
