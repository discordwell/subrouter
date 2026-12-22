package accounts

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// One torn record used to fail every save of the store, after the refresh
// token was spent: found on 2026-12-22 by the author of a planted fault.
func TestARenewedLoginIsSavedWhateverLiesBesideIt(t *testing.T) {
	const email = "chain@example.com"
	for name, spoil := range map[string]func(dir string) error{
		"a torn record": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "tin@example.com.json"), []byte(`{"email":"tin@exa`), 0o600)
		},
		"an empty record": func(dir string) error { return os.WriteFile(filepath.Join(dir, "tin@example.com.json"), nil, 0o600) },
		"a folder":        func(dir string) error { return os.Mkdir(filepath.Join(dir, "tin@example.com.json"), 0o700) },
		"a torn list of Claude's costs": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, ClaudeCostStateFile), []byte(`{"keys":`), 0o600)
		},
		"a second record of one name": func(dir string) error {
			second := filepath.Join(dir, "CHAIN@example.com.json")
			if _, err := os.Stat(second); err == nil {
				return nil // this file system knows no case
			}
			return os.WriteFile(second, []byte(`{"email":"CHAIN@example.com"}`), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := CodexStore{Dir: t.TempDir()}
			provider := newRotatingOAuthServer("refresh-gen-0")
			provider.start(t)
			seedChainAccount(t, store, email, "refresh-gen-0")
			if err := spoil(store.Dir); err != nil {
				t.Fatal(err)
			}
			account, _, err := store.FindStoredKey(email)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.RefreshStored(context.Background(), http.DefaultClient, account); err != nil {
				t.Fatalf("the renewal failed: %v", err)
			}
			if got := storedRefreshToken(t, store, email); got != "refresh-gen-1" {
				t.Fatalf("the file holds %q, and the provider has spent that one", got)
			}
		})
	}
}

func TestARenewalWaitsUntilItsLoginCanBeSaved(t *testing.T) {
	const email = "chain@example.com"
	t.Run("nothing is spent while there is no room", func(t *testing.T) {
		store := CodexStore{Dir: t.TempDir()}
		provider := newRotatingOAuthServer("refresh-gen-0")
		provider.start(t)
		seedChainAccount(t, store, email, "refresh-gen-0")
		account, _, _ := store.FindStoredKey(email)
		room := filepath.Join(store.Dir, "."+email+".json.room")
		if err := os.Mkdir(room, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.RefreshStored(context.Background(), http.DefaultClient, account); !errors.Is(err, fsutil.ErrNoRoom) {
			t.Fatalf("err = %v, want ErrNoRoom", err)
		}
		if n := provider.exchanges.Load(); n != 0 {
			t.Fatalf("%d refresh tokens were spent with no place for the next", n)
		}
		if err := os.Remove(room); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.RefreshStored(context.Background(), http.DefaultClient, account); err != nil {
			t.Fatal(err)
		}
		if left, _ := filepath.Glob(filepath.Join(store.Dir, ".*.room")); len(left) != 0 {
			t.Fatalf("a renewal leaves %v", left)
		}
	})
	t.Run("a place that fails under the exchange is tried again", func(t *testing.T) {
		store := CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
		provider := newRotatingOAuthServer("refresh-gen-0")
		provider.start(t)
		seedChainAccount(t, store, email, "refresh-gen-0")
		account, _, _ := store.FindStoredKey(email)
		away := store.Dir + "-away"
		client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			answer, err := http.DefaultTransport.RoundTrip(r)
			if err := errors.Join(os.Rename(store.Dir, away), os.WriteFile(store.Dir, nil, 0o600)); err != nil {
				t.Error(err)
			}
			time.AfterFunc(400*time.Millisecond, func() {
				if err := errors.Join(os.Remove(store.Dir), os.Rename(away, store.Dir)); err != nil {
					t.Error(err)
				}
			})
			return answer, err
		})}
		if _, _, err := store.RefreshStored(context.Background(), client, account); err != nil {
			t.Fatal(err)
		}
		if got := storedRefreshToken(t, store, email); got != "refresh-gen-1" {
			t.Fatalf("the file holds %q, and the provider has spent that one", got)
		}
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestASignInRepairsARecordThatCannotBeRead(t *testing.T) {
	owned := ownerAuth("tin@example.com", "user-tin", "ws-tin", "1")
	key, err := CodexOAuthIdentifier(owned)
	if err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"by its owner": key, "by its email": "tin@example.com", "by its email and workspace": "tin@example.com#ws-tin"} {
		t.Run(name, func(t *testing.T) {
			store := CodexStore{Dir: t.TempDir()}
			copper := ownerAuth("copper@example.com", "user-copper", "ws-copper", "1")
			for _, account := range []StoredCodexAccount{{Email: id, Auth: owned}, {Email: "copper", Auth: copper}} {
				if err := store.SaveStored(account); err != nil {
					t.Fatal(err)
				}
			}
			path := (StoredCodexAccount{Email: id}).SourcePath(store)
			whole, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			torn := whole[:len(whole)/2]
			if err := os.WriteFile(path, torn, 0o600); err != nil {
				t.Fatal(err)
			}

			stored, err := store.ListStored()
			if err != nil || len(stored) != 1 || stored[0].Email != "copper" {
				t.Fatalf("the store lists %+v (%v), want copper alone", stored, err)
			}
			if _, err := store.ListStoredStrict(); !errors.Is(err, ErrCredentialUnavailable) {
				t.Fatalf("a caller that moves the whole store is told %v", err)
			}
			unreadable := store.Unreadable()
			if len(unreadable) != 1 || unreadable[0].Login != "tin@example.com" || !strings.Contains(unreadable[0].Error(), path) {
				t.Fatalf("Unreadable() = %v, want tin@example.com and its file", unreadable)
			}

			again := ownerAuth("tin@example.com", "user-tin", "ws-tin", "2")
			account, _, err := store.ResolveCodexOAuthAccount(again)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SaveStored(account); err != nil {
				t.Fatal(err)
			}
			if left := store.Unreadable(); len(left) != 0 {
				t.Fatalf("after the sign-in still unreadable: %v", left)
			}
			if got, found, err := store.FindStoredKey(id); err != nil || !found || got.Auth.Tokens.RefreshToken != again.Tokens.RefreshToken {
				t.Fatalf("the account holds %+v (%v, %v), want the new login under its old name", got, found, err)
			}
			kept, _ := filepath.Glob(path + ".corrupt-*")
			if len(kept) != 1 {
				t.Fatalf("kept %v, want the old file beside the new one", kept)
			}
			if body, _ := os.ReadFile(kept[0]); string(body) != string(torn) {
				t.Fatal("the kept file is not the old one")
			}
		})
	}
}

// The rule that the save's look at every record was for.
func TestANameInAnotherCaseIsTheSameAccount(t *testing.T) {
	for first, again := range map[string]string{"apikey:Work": "apikey:work", "Tin@example.com#ws": "tin@example.com#ws"} {
		for _, legacy := range []bool{false, true} {
			store := CodexStore{Dir: t.TempDir()}
			auth := CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "sk-one"}
			if err := store.SaveStored(StoredCodexAccount{Email: first, Auth: auth}); err != nil {
				t.Fatal(err)
			}
			if legacy {
				if err := os.Rename(filepath.Join(store.Dir, emailToFilename(first)), filepath.Join(store.Dir, legacyEmailToFilename(first))); err != nil {
					t.Fatal(err)
				}
			}
			auth.OpenAIAPIKey = "sk-two"
			if err := store.SaveStored(StoredCodexAccount{Email: again, Auth: auth}); err != nil {
				t.Fatal(err)
			}
			stored, err := store.ListStored()
			if err != nil || len(stored) != 1 || stored[0].Email != first || stored[0].Auth.OpenAIAPIKey != "sk-two" {
				t.Fatalf("stored %+v (%v), want one account under its first name with the second key", stored, err)
			}
		}
	}
}
