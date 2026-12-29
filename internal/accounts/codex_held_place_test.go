package accounts

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The folder takes no new name any more once OpenAI has renewed a login, as on a full disk: until 2026-12-24 the new one was then
// lost, and the old one is spent. Now it is on the disk before anything else is tried, everybody reads it there, and the next turn
// that can puts it in its record's place. `sr attest-legacy` spends a refresh token too.
func TestARenewedCodexLoginOutlivesAFolderThatTakesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	const email = "chain@example.com"
	for how, renew := range map[string]func(CodexStore, *http.Client, StoredCodexAccount) (StoredCodexAccount, error){
		"a turn": func(store CodexStore, client *http.Client, account StoredCodexAccount) (StoredCodexAccount, error) {
			renewed, _, err := store.RefreshStored(context.Background(), client, account)
			return renewed, err
		},
		"attest-legacy": func(store CodexStore, client *http.Client, account StoredCodexAccount) (StoredCodexAccount, error) {
			return store.AttestStoredLegacyOAuth(context.Background(), client, account.Email)
		},
	} {
		t.Run(how, func(t *testing.T) {
			store := CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
			openAI := newRotatingOAuthServer("refresh-gen-0")
			openAI.start(t)
			seedChainAccount(t, store, email, "refresh-gen-0")
			account, _, _ := store.FindStoredKey(email)
			client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				answer, err := http.DefaultTransport.RoundTrip(r)
				_ = os.Chmod(store.Dir, 0o500)
				return answer, err
			})}
			t.Cleanup(func() { _ = os.Chmod(store.Dir, 0o700) })
			if served, err := renew(store, client, account); err != nil || served.Auth.Tokens.RefreshToken != "refresh-gen-1" {
				t.Fatalf("whoever renewed it goes on with %q (%v)", served.Auth.Tokens.RefreshToken, err)
			}
			for _, mode := range []os.FileMode{0o500, 0o700} { // the folder takes nothing still, and then it does
				if err := os.Chmod(store.Dir, mode); err != nil {
					t.Fatal(err)
				}
				listed, err := store.ListStored()
				if err != nil || len(listed) != 1 || listed[0].Auth.Tokens.RefreshToken != "refresh-gen-1" {
					t.Fatalf("a reader sees %+v (%v), and OpenAI has spent that login", listed, err)
				}
				if _, _, err := store.RefreshStoredIfExpired(context.Background(), http.DefaultClient, listed[0]); err != nil {
					t.Fatalf("the next turn: %v", err)
				}
			}
			var record StoredCodexAccount
			body, _ := os.ReadFile(account.SourcePath(store))
			_ = json.Unmarshal(body, &record)
			left, _ := filepath.Glob(filepath.Join(store.Dir, ".*.after-*"))
			if record.Auth.Tokens == nil || record.Auth.Tokens.RefreshToken != "refresh-gen-1" || len(left) != 0 || openAI.exchanges.Load() != 1 {
				t.Errorf("after it the record holds %+v, %d files lie beside it, and %d renewals were made", record.Auth.Tokens, len(left), openAI.exchanges.Load())
			}
		})
	}
}

// What is no login is not saved as one. OpenAI may leave out what did not change, and that one is a login: it was refused, and the
// old one is spent (found on 2026-12-24).
func TestWhichAnswersOfOpenAIAreALogin(t *testing.T) {
	token := testJWT("chain@example.com", time.Now().Add(time.Hour))
	for answer, want := range map[string]string{ // the refresh token that the record holds then
		`{}`: "", `{"refresh_token":"next"}`: "", `not an answer`: "", ``: "",
		`{"access_token":"` + token + `"}`:                            "refresh-gen-0",
		`{"access_token":"` + token + `","refresh_token":"next"}`:     "next",
		`{"access_token":"` + token + `","id_token":"` + token + `"}`: "refresh-gen-0",
	} {
		store := CodexStore{Dir: t.TempDir()}
		seedChainAccount(t, store, "chain@example.com", "refresh-gen-0")
		account, _, _ := store.FindStoredKey("chain@example.com")
		client := &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) { return jsonResponse(http.StatusOK, answer), nil })}
		_, renewed, err := store.RefreshStored(context.Background(), client, account)
		stored, _, _ := store.FindStoredKey("chain@example.com")
		got := stored.Auth.Tokens
		if want == "" {
			if err == nil || renewed || *got != *account.Auth.Tokens {
				t.Errorf("%q: renewed %v (%v), and the record holds %+v", answer, renewed, err, got)
			}
		} else if err != nil || !renewed || got.RefreshToken != want || got.AccessToken != token || got.IDToken == "" {
			t.Errorf("%q: renewed %v (%v), and the record holds %+v, want the new login with what is old in it", answer, renewed, err, got)
		}
	}
}
