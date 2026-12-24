package claude

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A move removes a profile only while it still serves the pair the move read
// and uploaded. A replaced pair keeps the profile and says so with its own
// error; a metadata-only rewrite is the same chain and does not stop it.
func TestRemoveProfileIfCredentialRemovesOnlyTheCredentialItWasShown(t *testing.T) {
	KeychainWithNoItemsForTest(t)
	store := Store{Dir: t.TempDir()}
	const name = "moved@example.com"
	uploaded := CredentialInfo{
		AccessToken:      "uploaded-access",
		RefreshToken:     "uploaded-refresh",
		ExpiresAt:        time.Now().Add(time.Hour).UnixMilli(),
		SubscriptionType: "pro",
	}
	if err := store.ImportProfileCredential(name, uploaded); err != nil {
		t.Fatal(err)
	}
	configDir := store.ClaudeConfigDir(name)

	rotated := uploaded
	rotated.AccessToken = "rotated-access"
	rotated.RefreshToken = "rotated-refresh"
	if err := store.WriteCredential(context.Background(), configDir, rotated); err != nil {
		t.Fatal(err)
	}
	removed, err := store.RemoveProfileIfCredentialContext(context.Background(), name, uploaded)
	if removed || !errors.Is(err, ErrProfileCredentialReplaced) {
		t.Fatalf("removal of a replaced credential: removed=%v err=%v; want kept with ErrProfileCredentialReplaced", removed, err)
	}
	if current, err := store.ReadCredential(context.Background(), configDir); err != nil || current == nil ||
		current.RefreshToken != "rotated-refresh" {
		t.Fatalf("after a refused removal the profile holds %+v (err %v); want the rotated pair", current, err)
	}

	metadataOnly := rotated
	metadataOnly.SubscriptionType = "max"
	removed, err = store.RemoveProfileIfCredentialContext(context.Background(), name, metadataOnly)
	if err != nil || !removed {
		t.Fatalf("removal of the same pair under other metadata: removed=%v err=%v", removed, err)
	}
	if _, ok := store.FindProfile(name); ok {
		t.Fatal("the profile is still registered after its removal")
	}
}

// A re-read that finds nothing is not a replacement: the profile is kept, and
// the error is not ErrProfileCredentialReplaced, which a move answers by
// deleting the server's copy.
func TestRemoveProfileIfCredentialKeepsAProfileItCannotConfirm(t *testing.T) {
	KeychainWithNoItemsForTest(t)
	store := Store{Dir: t.TempDir()}
	const name = "vanished@example.com"
	uploaded := CredentialInfo{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	if err := store.ImportProfileCredential(name, uploaded); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(store.ClaudeConfigDir(name), ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	removed, err := store.RemoveProfileIfCredentialContext(context.Background(), name, uploaded)
	if removed || err == nil || errors.Is(err, ErrProfileCredentialReplaced) {
		t.Fatalf("removal with no credential to compare: removed=%v err=%v; want kept with an error that is not a replacement", removed, err)
	}
	if _, ok := store.FindProfile(name); !ok {
		t.Fatal("the profile was removed although its credential could not be compared")
	}
}

// While HoldProfileRefresh runs, a refresh of the profile waits for it, so a
// move's read, upload and removal see no rotation. A refresh that waited
// through the removal finds the profile gone and presents nothing.
func TestHoldProfileRefreshHoldsOffARefreshThroughTheRemoval(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	uploaded, err := store.ReadCredential(context.Background(), configDir)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := &countingEndpoint{}
	refreshed := make(chan error, 1)
	err = store.HoldProfileRefresh(context.Background(), profile.Name, func() error {
		go func() {
			_, _, err := store.ForceRefreshCredential(context.Background(), endpoint.client(), profile)
			refreshed <- err
		}()
		select {
		case err := <-refreshed:
			return fmt.Errorf("a refresh ended while the refresh lock was held: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		removed, err := store.RemoveProfileIfCredentialContext(context.Background(), profile.Name, *uploaded)
		if err != nil || !removed {
			return fmt.Errorf("the held removal: removed %v, %v", removed, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-refreshed; err == nil || endpoint.posts.Load() != 0 {
		t.Fatalf("a refresh that waited out the removal: %v, and %d refresh tokens were presented", err, endpoint.posts.Load())
	}
}
