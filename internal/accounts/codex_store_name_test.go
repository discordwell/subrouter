package accounts

import (
	"errors"
	"testing"
	"time"
)

// nameStoreFixture is a store whose records answer to names a fragment of
// another record's name could reach: worker@ holds "work", data@ holds "a@",
// two workspaces share one login email, and one record is signed in with the
// email that is another one's key.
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
		oauth("codex-owner-2222", "worker@example.com", "ws-other"),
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
// label, its login email or the name views print for it (PATCHES §136), in any
// case. A stored key wins over an address. A fragment of any of those finds
// nothing, and a name that two records share is refused.
func TestFindStoredByNameMatchesOnlyAWholeName(t *testing.T) {
	store := nameStoreFixture(t)
	for name, want := range map[string]string{
		"worker@example.com":                     "worker@example.com",
		"WORKER@Example.com":                     "worker@example.com",
		"work":                                   "apikey:work",
		"apikey:work":                            "apikey:work",
		"owner@example.com":                      "codex-owner-1111",
		"Codex-Owner-1111":                       "codex-owner-1111",
		"codex-owner-aaaa":                       "codex-owner-aaaa",
		"wor":                                    "",
		"worker":                                 "",
		"a@example.com":                          "",
		"owner":                                  "",
		"codex-owner-":                           "",
		"example.com":                            "",
		"shared@example.com":                     "ambiguous",
		"OWNER@example.com (Workspace WS-OWNER)": "codex-owner-1111",
		"shared@example.com (workspace ws-shared-b)": "codex-owner-bbbb",
		"shared@example.com (workspace ws-share)":    "ambiguous",
		"owner@example.com (workspace ws-own)":       "",
	} {
		found, ok, err := store.FindStoredByName(name)
		got := map[bool]string{true: found.Email}[ok]
		if errors.Is(err, ErrAmbiguousStoredName) {
			got += "ambiguous"
		} else if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		if got != want {
			t.Errorf("FindStoredByName(%q) = %q, want %q", name, got, want)
		}
	}
}

// A key that is gone by the time the lock is held removes nothing. The daemon's
// unscoped DELETE goes by a part of a name too, and would take coworker@ then.
func TestRemoveStoredKeyRemovesOnlyThatKey(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	for _, key := range []string{"worker@example.com", "coworker@example.com"} {
		if err := store.SaveStored(StoredCodexAccount{Email: key, Auth: CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-one"}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, there := range []bool{true, false} {
		if _, removed, err := store.RemoveStoredKey("worker@example.com"); removed != there || err != nil {
			t.Fatalf("removed %v (%v), want %v", removed, err, there)
		}
	}
	if left, err := store.ListStored(); err != nil || len(left) != 1 || left[0].Email != "coworker@example.com" {
		t.Fatalf("the store holds %+v (%v), want coworker@ alone", left, err)
	}
}
