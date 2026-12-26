package accounts

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fillDisk writes until the disk of dir takes nothing more.
func fillDisk(dir string) {
	file, err := os.Create(filepath.Join(dir, "fill"))
	if err != nil {
		return
	}
	defer file.Close()
	for range 3 {
		for size := 1 << 20; size > 0; size /= 2 {
			body := make([]byte, size)
			_, _ = rand.Read(body)
			for err := error(nil); err == nil; {
				_, err = file.Write(body)
			}
		}
		_ = file.Sync()
	}
}

// The disk fills up during a renewal, or the folder takes no new name: until
// 2026-12-24 the new login was then lost, and the old one is spent. Now it is on
// the disk before anything else is tried, everybody reads it there, and the
// next turn that can puts it in its record's place. Only APFS fails on a full
// disk as it did, so that half runs where SMALLDISK names the mount of a small
// image of it.
func TestARenewedCodexLoginOutlivesAFolderThatTakesNothing(t *testing.T) {
	const email = "chain@example.com"
	for _, how := range []string{"a folder that takes no new name", "a full disk"} {
		t.Run(how, func(t *testing.T) {
			dir, spoil, mend := t.TempDir(), func(string) {}, func(string) {}
			if how == "a full disk" {
				if dir = os.Getenv("SMALLDISK"); dir == "" {
					t.Skip("no SMALLDISK")
				}
				spoil = func(string) { fillDisk(dir) }
				mend = func(string) { _ = os.Remove(filepath.Join(dir, "fill")); time.Sleep(200 * time.Millisecond) }
			} else {
				if os.Geteuid() == 0 {
					t.Skip("root writes everywhere")
				}
				spoil = func(store string) { _ = os.Chmod(store, 0o500) }
				mend = func(store string) { _ = os.Chmod(store, 0o700) }
			}
			store := CodexStore{Dir: filepath.Join(dir, "accounts")}
			provider := newRotatingOAuthServer("refresh-gen-0")
			provider.start(t)
			seedChainAccount(t, store, email, "refresh-gen-0")
			account, _, _ := store.FindStoredKey(email)
			client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				answer, err := http.DefaultTransport.RoundTrip(r)
				spoil(store.Dir)
				return answer, err
			})}
			t.Cleanup(func() { mend(store.Dir) })

			served, _, err := store.RefreshStored(context.Background(), client, account)
			if err != nil || served.Auth.Tokens.RefreshToken != "refresh-gen-1" {
				t.Fatalf("the turn that renewed goes out with %q (%v)", served.Auth.Tokens.RefreshToken, err)
			}
			listed, err := store.ListStoredReadOnly()
			if err != nil || len(listed) != 1 || listed[0].Auth.Tokens.RefreshToken != "refresh-gen-1" {
				t.Fatalf("a reader sees %+v (%v), and the provider has spent that login", listed, err)
			}
			if _, _, err := store.RefreshStoredIfExpired(context.Background(), http.DefaultClient, listed[0]); err != nil {
				t.Fatalf("the next turn: %v", err)
			}
			mend(store.Dir)
			if _, _, err := store.RefreshStoredIfExpired(context.Background(), http.DefaultClient, listed[0]); err != nil {
				t.Fatalf("a turn with room again: %v", err)
			}
			var record StoredCodexAccount
			body, _ := os.ReadFile(account.SourcePath(store))
			_ = json.Unmarshal(body, &record)
			left, _ := filepath.Glob(filepath.Join(store.Dir, ".*.after-*"))
			if record.Auth.Tokens == nil || record.Auth.Tokens.RefreshToken != "refresh-gen-1" || len(left) != 0 || provider.exchanges.Load() != 1 {
				t.Fatalf("after it the record holds %+v, %d files lie beside it, and %d renewals were made", record.Auth.Tokens, len(left), provider.exchanges.Load())
			}
		})
	}
}

// The same for the other place that spends a Codex refresh token.
func TestAnAttestedCodexLoginOutlivesAFolderThatTakesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	t.Setenv("HOME", t.TempDir())
	const email = "chain@example.com"
	store := CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	provider := newRotatingOAuthServer("refresh-gen-0")
	provider.start(t)
	seedChainAccount(t, store, email, "refresh-gen-0")
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		answer, err := http.DefaultTransport.RoundTrip(r)
		_ = os.Chmod(store.Dir, 0o500)
		return answer, err
	})}
	t.Cleanup(func() { _ = os.Chmod(store.Dir, 0o700) })
	if _, err := store.AttestStoredLegacyOAuth(context.Background(), client, email); err != nil {
		t.Fatal(err)
	}
	listed, err := store.ListStoredReadOnly()
	if err != nil || len(listed) != 1 || listed[0].Auth.Tokens.RefreshToken != "refresh-gen-1" || listed[0].OAuthCredentialOrigin != CodexOAuthOriginServerAttested {
		t.Fatalf("a reader sees %+v (%v), and the provider has spent that login", listed, err)
	}
}

// OpenAI may leave out of its answer what did not change. The new login was
// then refused, and the old one is spent (found on 2026-12-24).
func TestACodexAnswerWithoutWhatDidNotChangeIsALogin(t *testing.T) {
	for left, want := range map[string]string{"id_token": "refresh-gen-1", "refresh_token": "refresh-gen-0"} {
		t.Run(left, func(t *testing.T) {
			store := CodexStore{Dir: t.TempDir()}
			provider := newRotatingOAuthServer("refresh-gen-0")
			provider.start(t)
			seedChainAccount(t, store, "chain@example.com", "refresh-gen-0")
			account, _, _ := store.FindStoredKey("chain@example.com")
			var answer map[string]string
			client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				res, err := http.DefaultTransport.RoundTrip(r)
				if err != nil {
					return nil, err
				}
				_ = json.NewDecoder(res.Body).Decode(&answer)
				delete(answer, left)
				body, _ := json.Marshal(answer)
				res.Body = io.NopCloser(strings.NewReader(string(body)))
				return res, nil
			})}
			if _, _, err := store.RefreshStored(context.Background(), client, account); err != nil {
				t.Fatal(err)
			}
			stored, _, _ := store.FindStoredKey("chain@example.com")
			got := stored.Auth.Tokens
			if got.RefreshToken != want || got.AccessToken != answer["access_token"] || got.IDToken == "" {
				t.Fatalf("the record holds %+v, want the new login with what is old in it", got)
			}
		})
	}
}
