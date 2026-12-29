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

// A profile marked as moving (PATCHES §123) refuses a refresh before the token endpoint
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
	if err := store.MarkProfileMoving("work", "box", ""); err != nil {
		t.Fatal(err)
	}
	profile, _ := store.FindProfile("work")
	endpoint := &rotatingEndpoint{}
	client := &http.Client{Transport: endpoint}
	// Nor does it wait for a Claude Code that holds the login's lock.
	claudeCode := startFakeClaudeCode(t, store.ClaudeConfigDir("work"))
	started := time.Now()
	if _, _, err := store.ForceRefreshCredential(context.Background(), client, profile); !errors.Is(err, ErrProfileMoving) {
		t.Fatalf("forced refresh of a marked profile: %v, want ErrProfileMoving", err)
	}
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), client, profile); !errors.Is(err, ErrProfileMoving) {
		t.Fatalf("refresh of a marked, expired profile: %v, want ErrProfileMoving", err)
	}
	claudeCode.release()
	if took := time.Since(started); endpoint.issued != 0 || took > time.Second {
		t.Fatalf("a marked profile reached the token endpoint %d times, and took %s", endpoint.issued, took)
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
