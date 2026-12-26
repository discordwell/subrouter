package claude

import (
	"context"
	"os"
	"testing"
	"time"
)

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
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), (&countingEndpoint{during: tear}).client(), profile); err != nil {
		t.Errorf("the renewal failed: %v", err)
	}
	if err := os.WriteFile(store.ProfilesPath(), list, 0o600); err != nil {
		t.Fatal(err)
	}
	credential, err := store.ReadCredential(context.Background(), store.ClaudeConfigDir(profile.Name))
	if err != nil || credential == nil || credential.RefreshToken != "subrouter-refresh" {
		t.Fatalf("the profile holds %+v (%v), and the provider has spent that one", credential, err)
	}
}
