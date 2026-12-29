package accounts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func activeRefreshToken(t *testing.T) string {
	t.Helper()
	auth, ok, err := ReadActiveCodexAuth()
	if err != nil || !ok || auth.Tokens == nil {
		t.Fatalf("Codex has no login: %+v (%v)", auth, err)
	}
	return auth.Tokens.RefreshToken
}

// A login that `sr switch` gives to the person's own Codex leaves the pool, and the command can say so. When one of the two can't
// be written the other stays as it was: a login that both go on with ends with the first renewal.
func TestASwitchTakesALoginOutOfThePool(t *testing.T) {
	for origin, served := range map[CodexOAuthCredentialOrigin]bool{
		CodexOAuthOriginIsolatedServerLogin: true, CodexOAuthOriginServerAttested: true, CodexOAuthOriginInteractiveImport: false, "": false,
	} {
		store, record := besideACodex(t, CodexStore{}, origin, noLogin, time.Hour)
		now := func() CodexOAuthCredentialOrigin {
			stored, _, err := store.FindStoredKey(record.Email)
			if err != nil {
				t.Fatal(err)
			}
			return stored.OAuthCredentialOrigin
		}
		codex := os.Getenv("CODEX_HOME")
		if err := os.WriteFile(codex, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.SwitchActiveStored(record.Email); err == nil || now() != origin {
			t.Errorf("origin %q: a switch that failed (%v) made it %q", origin, err, now())
		}
		if err := os.Remove(codex); err != nil {
			t.Fatal(err)
		}
		if served && os.Geteuid() != 0 { // root writes everywhere
			err := os.Chmod(store.Dir, 0o500)
			_, _, switched := store.SwitchActiveStored(record.Email)
			if _, has, _ := ReadActiveCodexAuth(); switched == nil || has {
				t.Errorf("origin %q: Codex has the login (%v), and its record could not be written (%v)", origin, has, switched)
			}
			if err := errors.Join(err, os.Chmod(store.Dir, 0o700)); err != nil {
				t.Fatal(err)
			}
		}
		want := origin
		if served {
			want = CodexOAuthOriginInteractiveImport
		}
		activated, left, err := store.SwitchActiveStored(record.Email)
		if err != nil || left != served || activated.OAuthCredentialOrigin != want || now() != want || activeRefreshToken(t) != "old-refresh" {
			t.Errorf("origin %q: left the pool %v (%v), and is now %q; want %v and %q", origin, left, err, now(), served, want)
		}
	}
}

// Codex gets the login as it was stored, with what this program does not know in it, and the login that it had lies beside
// that. One that looks meanwhile finds the one or the other, and never none. A key goes without its empty tokens: with them Codex
// takes it for a ChatGPT login.
func TestCodexGetsTheLoginAsItWasStored(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	store := CodexStore{Dir: t.TempDir()}
	previous := `{"auth_mode":"chatgpt","tokens":{"access_token":"previous"}}`
	for path, body := range map[string]string{
		filepath.Join(store.Dir, emailToFilename("b@example.com")): `{"email":"b@example.com","auth":{"auth_mode":"chatgpt","tokens":{"access_token":"next"},"of_a_later_codex":"kept"}}`,
		filepath.Join(store.Dir, emailToFilename("apikey:work")):   `{"email":"apikey:work","auth":{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test","tokens":{"id_token":""}}}`,
		filepath.Join(store.Dir, "._b@example.com.json"):           "\x00\x01", // macOS puts such files beside others on some disks
		DefaultCodexAuthPath():                                     previous,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// What an earlier build may have left behind.
	if err := os.Mkdir(DefaultCodexAuthPath()+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	if all, err := store.List(); err != nil || len(all) != 2 {
		t.Errorf("the store lists %+v (%v), want the two accounts", all, err)
	}
	ctx, stop := context.WithCancel(t.Context())
	var none error
	var codex sync.WaitGroup
	codex.Go(func() {
		for ctx.Err() == nil {
			_, err := os.ReadFile(DefaultCodexAuthPath())
			none = cmp.Or(none, err)
		}
	})
	got := func(id string) (active map[string]any) {
		if _, _, err := store.SwitchActiveStored(id); err != nil {
			t.Fatal(err)
		}
		body, _ := os.ReadFile(DefaultCodexAuthPath())
		if err := json.Unmarshal(body, &active); err != nil {
			t.Fatal(err)
		}
		return active
	}
	if active := got("b@example.com"); active["of_a_later_codex"] != "kept" || active["tokens"].(map[string]any)["access_token"] != "next" {
		t.Errorf("Codex got %v", active)
	}
	if backup, err := os.ReadFile(DefaultCodexAuthPath() + ".bak"); string(backup) != previous {
		t.Errorf("beside it lies %s (%v), want what was there before", backup, err)
	}
	if active := got("apikey:work"); active["OPENAI_API_KEY"] != "sk-test" || active["tokens"] != nil {
		t.Errorf("Codex got %v, want the key alone", active)
	}
	stop()
	if codex.Wait(); none != nil {
		t.Errorf("a Codex that looked meanwhile found no login: %v", none)
	}
}

// Somebody switches Codex to b while the login of a, which Codex had, is being renewed. The renewal does not write a over b.
func TestARenewalWritesNothingOverASwitch(t *testing.T) {
	store, a := besideACodex(t, CodexStore{}, "", sameLogin, -time.Hour)
	b := storedOAuthAccount("b@example.com", "b", time.Now().Add(time.Hour))
	if err := store.SaveStored(b); err != nil {
		t.Fatal(err)
	}
	waits, done := make(chan struct{}, 1), make(chan error, 1)
	activeCodexAuthWriteWaiting = func() { waits <- struct{}{} }
	afterActiveCodexAuthSyncRead = func() {
		afterActiveCodexAuthSyncRead = nil
		go func() {
			_, _, err := store.SwitchActiveStored(b.Email)
			done <- err
		}()
		// The switch waits for the renewal's write, or it has written b already, and that write is about to go over it.
		select {
		case <-waits:
		case err := <-done:
			done <- err
		}
	}
	defer func() { afterActiveCodexAuthSyncRead, activeCodexAuthWriteWaiting = nil, nil }()
	client := &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return refreshResponse("new", a.Email, time.Now().Add(time.Hour)), nil
	})}
	if _, renewed, err := store.RefreshStoredIfExpired(context.Background(), client, a); err != nil || !renewed {
		t.Fatalf("renewed %v (%v)", renewed, err)
	}
	if afterActiveCodexAuthSyncRead != nil {
		t.Fatal("the renewal kept the new login from Codex, which has the old one")
	}
	if err := <-done; err != nil || activeRefreshToken(t) != "b-refresh" {
		t.Errorf("Codex has %s (%v), want the login that it was switched to", activeRefreshToken(t), err)
	}
}

// Codex gets the new login when `sr` renews the one that it has. The renewal of another leaves ~/.codex alone: a lock there that
// `sudo sr` left, which nobody else can open, does not stop it, and where there is no such folder it makes none.
func TestARenewalLeavesCodexALogin(t *testing.T) {
	client := &http.Client{Transport: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return refreshResponse("new", "alice@example.com", time.Now().Add(time.Hour)), nil
	})}
	for personal, has := range map[personalLogin]string{sameLogin: "new-refresh", otherLogin: "personal-refresh", noLogin: ""} {
		store, record := besideACodex(t, CodexStore{}, "", personal, -time.Hour)
		if personal == otherLogin {
			if err := errors.Join(os.Remove(activeCodexAuthWriteLockPath()), os.Mkdir(activeCodexAuthWriteLockPath(), 0o700)); err != nil {
				t.Fatal(err)
			}
		}
		if _, renewed, err := store.RefreshStoredIfExpired(context.Background(), client, record); err != nil || !renewed {
			t.Errorf("%s: renewed %v (%v)", personal, renewed, err)
		}
		if has != "" && activeRefreshToken(t) != has {
			t.Errorf("%s: Codex has %s now, want %s", personal, activeRefreshToken(t), has)
		}
		if _, err := os.Stat(os.Getenv("CODEX_HOME")); (err == nil) != (has != "") {
			t.Errorf("%s: the folder of Codex: %v", personal, err)
		}
	}
}
