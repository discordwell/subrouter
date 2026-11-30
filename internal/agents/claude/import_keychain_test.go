package claude

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// rotatingEndpoint answers every token refresh with the next pair, as the provider does.
type rotatingEndpoint struct{ issued int }

func (e *rotatingEndpoint) RoundTrip(req *http.Request) (*http.Response, error) {
	e.issued++
	body := `{"access_token":"rotated-access","refresh_token":"rotated-refresh","expires_in":28800}`
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK",
		Header:  http.Header{"Content-Type": []string{"application/json"}},
		Body:    io.NopCloser(strings.NewReader(body)),
		Request: req,
	}, nil
}

// A macOS daemon receiving a moved account (PATCHES §117 asks whether account import works
// there): the import puts the credential in the profile's .credentials.json and no keychain
// item, a refresh writes the rotated pair back to that file, and the next read serves it. A
// keychain item left under the profile could otherwise shadow the file with a spent pair.
func TestAnImportedProfileOnAKeychainMachineRefreshesIntoItsFile(t *testing.T) {
	kc := newFakeKeychain()
	swapKeychain(t, kc)
	store := Store{Dir: filepath.Join(t.TempDir(), ".subrouter", "codex")}
	if err := os.MkdirAll(store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportProfileCredential("work", CredentialInfo{
		AccessToken: "moved-access", RefreshToken: "moved-refresh", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	configDir := store.ClaudeConfigDir("work")
	if _, held, _ := kc.read(context.Background(), wantKeychainService(configDir), currentUsername(t)); held {
		t.Fatal("the import left a keychain item")
	}
	profile, _ := store.FindProfile("work")
	endpoint := &rotatingEndpoint{}
	if _, _, err := store.ForceRefreshCredential(context.Background(), &http.Client{Transport: endpoint}, profile); err != nil {
		t.Fatalf("refresh of the imported profile: %v", err)
	}
	if endpoint.issued != 1 {
		t.Fatalf("the token endpoint saw %d refreshes, want 1", endpoint.issued)
	}
	body, err := os.ReadFile(filepath.Join(configDir, ".credentials.json"))
	if err != nil || !strings.Contains(string(body), "rotated-refresh") {
		t.Fatalf("the rotated pair is not in the profile's file: %v", err)
	}
	if _, held, _ := kc.read(context.Background(), wantKeychainService(configDir), currentUsername(t)); held {
		t.Fatal("the refresh wrote a keychain item beside the file")
	}
	credential, err := store.ReadCredential(context.Background(), configDir)
	if err != nil || credential == nil || credential.RefreshToken != "rotated-refresh" {
		t.Fatalf("the next read serves %+v, %v; want the rotated pair", credential, err)
	}
}

// A profile marked as moving (PATCHES §117) refuses a refresh before the token endpoint
// is asked, on a keychain machine as anywhere.
func TestAMarkedProfileRefusesARefreshBeforeAskingTheProvider(t *testing.T) {
	swapKeychain(t, newFakeKeychain())
	store := Store{Dir: filepath.Join(t.TempDir(), ".subrouter", "codex")}
	if err := os.MkdirAll(store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportProfileCredential("work", CredentialInfo{
		AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Now().Add(-time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkProfileMoving("work", "box"); err != nil {
		t.Fatal(err)
	}
	profile, _ := store.FindProfile("work")
	endpoint := &rotatingEndpoint{}
	client := &http.Client{Transport: endpoint}
	if _, _, err := store.ForceRefreshCredential(context.Background(), client, profile); !errors.Is(err, ErrProfileMoving) {
		t.Fatalf("forced refresh of a marked profile: %v, want ErrProfileMoving", err)
	}
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), client, profile); !errors.Is(err, ErrProfileMoving) {
		t.Fatalf("refresh of a marked, expired profile: %v, want ErrProfileMoving", err)
	}
	if endpoint.issued != 0 {
		t.Fatalf("a marked profile reached the token endpoint %d times", endpoint.issued)
	}
	listed, err := store.ListAccounts(context.Background())
	if err != nil || len(listed) != 0 {
		t.Fatalf("a marked profile is listed to serve: %v, %v", listed, err)
	}
	if err := store.ClearProfileMoving("work"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), client, profile); err != nil || endpoint.issued != 1 {
		t.Fatalf("after the mark comes off the expired profile refreshes: %v, %d refreshes", err, endpoint.issued)
	}
}
