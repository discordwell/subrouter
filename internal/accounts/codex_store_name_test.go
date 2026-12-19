package accounts

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// nameStoreFixture is a store whose records answer to names a fragment of
// another record's name could reach: worker@ holds "work", data@ holds "a@",
// and two workspaces share one login email.
func nameStoreFixture(t *testing.T) CodexStore {
	t.Helper()
	store := CodexStore{Dir: t.TempDir()}
	oauth := func(key, login, workspace string) StoredCodexAccount {
		return StoredCodexAccount{Email: key, Provider: ProviderCodex, Auth: CodexAuthFile{
			AuthMode: "chatgpt", Tokens: &CodexTokens{
				AccessToken: "access-" + key, RefreshToken: "refresh-" + key,
				IDToken: testJWT(login, time.Now().Add(time.Hour)), AccountID: workspace,
			},
		}}
	}
	for _, account := range []StoredCodexAccount{
		oauth("worker@example.com", "worker@example.com", "ws-worker"),
		oauth("data@example.com", "data@example.com", "ws-data"),
		oauth("codex-owner-1111", "owner@example.com", "ws-owner"),
		oauth("codex-owner-aaaa", "shared@example.com", "ws-shared-a"),
		oauth("codex-owner-bbbb", "shared@example.com", "ws-shared-b"),
		{Email: "apikey:work", Auth: CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-work"}},
	} {
		if err := store.SaveStored(account); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// A destructive command names a record in full: its stored key, an API key's
// label, its login email or the name views print for it, in any case. A
// fragment of any of those finds nothing.
func TestFindStoredByNameMatchesOnlyAWholeName(t *testing.T) {
	store := nameStoreFixture(t)
	for name, want := range map[string]string{
		"worker@example.com": "worker@example.com",
		"WORKER@Example.com": "worker@example.com",
		"work":               "apikey:work",
		"apikey:work":        "apikey:work",
		"owner@example.com":  "codex-owner-1111",
		"Codex-Owner-1111":   "codex-owner-1111",
		"codex-owner-aaaa":   "codex-owner-aaaa",
		"wor":                "",
		"worker":             "",
		"a@example.com":      "",
		"owner":              "",
		"codex-owner-":       "",
		"example.com":        "",
	} {
		found, ok, err := store.FindStoredByName(name)
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		if got := map[bool]string{true: found.Email}[ok]; got != want {
			t.Errorf("FindStoredByName(%q) = %q, want %q", name, got, want)
		}
	}
}

// A login email two workspaces share is ambiguous, and the answer names both
// stored keys so either can be chosen by its key.
func TestFindStoredByNameRefusesANameTwoRecordsShare(t *testing.T) {
	store := nameStoreFixture(t)
	_, ok, err := store.FindStoredByName("shared@example.com")
	if ok || !errors.Is(err, ErrAmbiguousStoredName) {
		t.Fatalf("shared login email: ok=%v err=%v, want ErrAmbiguousStoredName", ok, err)
	}
	for _, key := range []string{"codex-owner-aaaa", "codex-owner-bbbb"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("ambiguity %q does not name %s", err, key)
		}
	}
	if _, ok, err := store.RemoveStoredByName("shared@example.com"); ok || err == nil {
		t.Fatalf("an ambiguous name removed a record: ok=%v err=%v", ok, err)
	}
	if all, _ := store.ListStored(); len(all) != 6 {
		t.Fatalf("an ambiguous name changed the store: %d records, want 6", len(all))
	}
}

// RemoveStoredByName unlinks the record the whole name finds and nothing a
// fragment reaches; RemoveStored's substring fallback, which the daemon's
// unscoped DELETE still uses, would take worker@ for "worker".
func TestRemoveStoredByNameRemovesOnlyTheNamedRecord(t *testing.T) {
	store := nameStoreFixture(t)
	if _, ok, err := store.RemoveStoredByName("worker"); ok || err != nil {
		t.Fatalf("a fragment removed a record: ok=%v err=%v", ok, err)
	}
	if _, ok, _ := store.FindStored("worker@example.com"); !ok {
		t.Fatal("worker@example.com is gone after a fragment's removal")
	}
	removed, ok, err := store.RemoveStoredByName("Worker@example.com")
	if err != nil || !ok || removed.Email != "worker@example.com" {
		t.Fatalf("whole-name removal = %+v ok=%v err=%v", removed.Email, ok, err)
	}
	all, err := store.ListStored()
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range all {
		if account.Email == "worker@example.com" {
			t.Fatal("the named record is still stored")
		}
	}
	if len(all) != 5 {
		t.Fatalf("%d records left, want 5: the removal took more than the named one", len(all))
	}
}
