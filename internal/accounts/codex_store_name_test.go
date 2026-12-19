package accounts

import (
	"errors"
	"slices"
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

// A login email two workspaces share is ambiguous; each record's stored key
// still selects it alone.
func TestFindStoredByNameRefusesANameTwoRecordsShare(t *testing.T) {
	store := nameStoreFixture(t)
	_, ok, err := store.FindStoredByName("shared@example.com")
	if ok || !errors.Is(err, ErrAmbiguousStoredName) {
		t.Fatalf("shared login email: ok=%v err=%v, want ErrAmbiguousStoredName", ok, err)
	}
	for _, key := range []string{"codex-owner-aaaa", "codex-owner-bbbb"} {
		if found, ok, err := store.FindStoredByName(key); err != nil || !ok || found.Email != key {
			t.Errorf("FindStoredByName(%q) = %q ok=%v err=%v", key, found.Email, ok, err)
		}
	}
}

// RemoveStoredKey unlinks the record stored under exactly that key and
// nothing a fragment reaches. A key that is gone by the time the lock is held
// removes nothing; RemoveStored's substring fallback, which the daemon's
// unscoped DELETE still uses, would take coworker@ for "worker@example.com"
// then.
func TestRemoveStoredKeyRemovesOnlyThatKey(t *testing.T) {
	store := nameStoreFixture(t)
	if err := store.SaveStored(StoredCodexAccount{Email: "coworker@example.com", Provider: ProviderCodex,
		Auth: CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-coworker"}}); err != nil {
		t.Fatal(err)
	}
	keys := func() []string {
		all, err := store.ListStored()
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, account := range all {
			keys = append(keys, account.Email)
		}
		slices.Sort(keys)
		return keys
	}
	before := keys()
	for _, notAKey := range []string{"worker", "work", "", "owner@example.com"} {
		if _, ok, err := store.RemoveStoredKey(notAKey); ok || err != nil {
			t.Fatalf("RemoveStoredKey(%q) removed a record: ok=%v err=%v", notAKey, ok, err)
		}
	}
	if !slices.Equal(keys(), before) {
		t.Fatalf("names that are not keys changed the store: %v", keys())
	}
	removed, ok, err := store.RemoveStoredKey("worker@example.com")
	if err != nil || !ok || removed.Email != "worker@example.com" {
		t.Fatalf("RemoveStoredKey(worker@example.com) = %q ok=%v err=%v", removed.Email, ok, err)
	}
	if _, ok, err := store.RemoveStoredKey("worker@example.com"); ok || err != nil {
		t.Fatalf("a key already gone removed another record: ok=%v err=%v", ok, err)
	}
	want := slices.DeleteFunc(before, func(key string) bool { return key == "worker@example.com" })
	if got := keys(); !slices.Equal(got, want) {
		t.Fatalf("store holds %v, want %v", got, want)
	}
}
