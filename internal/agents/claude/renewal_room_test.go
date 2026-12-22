package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/fsutil"
)

// A renewal has nowhere to go on a full disk: the rescue of PATCHES §34 lies
// on the same one. So no refresh token is spent before its successor has room.
func TestNoRefreshTokenIsSpentWhileItsSuccessorHasNoRoom(t *testing.T) {
	kc := newFakeKeychain()
	swapKeychain(t, kc)
	store, profile := keychainOnlyProfile(t, kc, "work", credentialJSON(t, "expired-access", "still-good", time.Now().Add(-time.Hour)))
	room := filepath.Join(store.ClaudeConfigDir(profile.Name), "..credentials.json.room")
	if err := os.Mkdir(room, 0o700); err != nil {
		t.Fatal(err)
	}
	endpoint := &tokenEndpoint{}
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(nil), profile); !errors.Is(err, fsutil.ErrNoRoom) {
		t.Fatalf("err = %v, want ErrNoRoom", err)
	}
	if spent := endpoint.tokensPresented(); len(spent) != 0 {
		t.Fatalf("%q presented with no place for the next", spent)
	}
	if err := os.Remove(room); err != nil {
		t.Fatal(err)
	}
	if _, renewed, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(nil), profile); err != nil || !renewed {
		t.Fatalf("renewed %v, %v, once there is room", renewed, err)
	}
	if _, err := os.Stat(room); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the renewal leaves what held its room: %v", err)
	}
}

func TestARenewalIsKeptWhenTheProfileListIsTornUnderIt(t *testing.T) {
	kc := newFakeKeychain()
	swapKeychain(t, kc)
	store, profile := keychainOnlyProfile(t, kc, "work", credentialJSON(t, "expired-access", "about-to-be-spent", time.Now().Add(-time.Hour)))
	list, err := os.ReadFile(store.ProfilesPath())
	if err != nil {
		t.Fatal(err)
	}
	tear := func() {
		if err := os.WriteFile(store.ProfilesPath(), list[:len(list)/2], 0o600); err != nil {
			t.Error(err)
		}
	}
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), (&tokenEndpoint{}).client(tear), profile); err != nil {
		t.Errorf("the renewal failed: %v", err)
	}
	if err := os.WriteFile(store.ProfilesPath(), list, 0o600); err != nil {
		t.Fatal(err)
	}
	credential, err := store.ReadCredential(context.Background(), store.ClaudeConfigDir(profile.Name))
	if err != nil || credential == nil || credential.RefreshToken != "minted-refresh-1" {
		t.Fatalf("the profile holds %+v (%v), and the provider has spent that one", credential, err)
	}
}
