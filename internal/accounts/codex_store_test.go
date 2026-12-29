package accounts

import (
	"context"
	"testing"
	"time"
)

// A repair puts a new login into the place of one of the same user in the same workspace, and of no other: that account would go on
// with somebody else's chats. A record of an old Codex, which names nobody, is not repaired either.
func TestARepairTakesNoOtherLogin(t *testing.T) {
	const name = "owner@example.com"
	mine := ownerAuth(name, "me", "home", "old")
	token := testJWT(name, time.Now().Add(time.Hour))
	nobody := func(refresh string) CodexAuthFile {
		return CodexAuthFile{AuthMode: "chatgpt", Tokens: &CodexTokens{AccessToken: token, IDToken: token, RefreshToken: refresh}}
	}
	for what, c := range map[string]struct {
		stored, next  CodexAuthFile
		repair, saves bool
	}{
		"the same user and workspace":       {mine, ownerAuth(name, "me", "home", "new"), true, true},
		"another workspace":                 {mine, ownerAuth(name, "me", "team", "new"), false, false},
		"another user":                      {mine, ownerAuth(name, "you", "home", "new"), false, false},
		"a login that names nobody":         {mine, nobody("new"), false, false},
		"a record that names nobody":        {nobody("old"), ownerAuth(name, "me", "home", "new"), false, true},
		"a login without its refresh token": {mine, ownerAuth(name, "me", "home", ""), false, true},
	} {
		for how, put := range map[string]func(CodexStore) error{
			"repaired": func(store CodexStore) error {
				return store.ReplaceStoredOAuthWithIsolated(context.Background(), name, c.next)
			},
			"saved": func(store CodexStore) error {
				return store.SaveStored(StoredCodexAccount{Email: name, Auth: c.next})
			},
		} {
			store := storeWith(t, StoredCodexAccount{Email: name, Auth: c.stored})
			good, want := c.repair, "old"
			if how == "saved" {
				good = c.saves
			}
			if good {
				want = c.next.Tokens.RefreshToken
			}
			if err := put(store); (err == nil) != good || storedRefreshToken(t, store, name) != want {
				t.Errorf("%s, %s: %v, and the record holds %q, want %q", what, how, err, storedRefreshToken(t, store, name), want)
			}
			if stored, _, _ := store.FindStoredKey(name); how == "repaired" && (ReadCodexServingCheck().Refusal(stored) == "") != good {
				t.Errorf("%s: the daemon serves the record it was not to serve, or refuses the one that was repaired", what)
			}
		}
	}
}

// a_b never overwrites the login of a+b, which has the same file name, and no
// name makes a hidden file.
func TestCodexStoreRejectsDistinctIdentifiersWithSameStorageKey(t *testing.T) {
	store := CodexStore{Dir: t.TempDir()}
	save := func(name, key string) error {
		return store.SaveStored(StoredCodexAccount{Email: name, Provider: ProviderCodex, Auth: CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: key}})
	}
	if err := save("a+b@example.com", "sk-first"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a_b@example.com", ".hidden@example.com"} {
		if err := save(name, "sk-second"); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	stored, err := store.ListStored()
	if err != nil || len(stored) != 1 || stored[0].Email != "a+b@example.com" || stored[0].Auth.OpenAIAPIKey != "sk-first" {
		t.Fatalf("the store holds %+v (%v), want the first one alone", stored, err)
	}
}
