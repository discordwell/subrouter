package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// The status rows carry the day each login ends, and the person is told of the one that
// ends soon.
func TestUsageStatusSaysWhenAClaudeLoginEnds(t *testing.T) {
	store := agentclaude.Store{Dir: t.TempDir()}
	soon := time.Now().Add(4 * 24 * time.Hour).Truncate(time.Millisecond)
	ends := map[string]time.Time{"soon": soon, "later": soon.Add(20 * 24 * time.Hour), "unknown": {}}
	for name, end := range ends {
		credential := agentclaude.CredentialInfo{AccessToken: name + "-a", RefreshToken: name + "-r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
		if !end.IsZero() {
			credential.RefreshTokenExpiresAt = end.UnixMilli()
		}
		if err := store.ImportProfileCredential(name, credential); err != nil {
			t.Fatal(err)
		}
	}
	ref := &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: store, client: &http.Client{
		Transport: proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}),
	}}
	for range 3 {
		statuses := ref.UsageStatusesFresh(context.Background())
		if len(statuses) != len(ends) {
			t.Fatalf("%d rows, want %d", len(statuses), len(ends))
		}
		for _, status := range statuses {
			if !status.LoginEndsAt.Equal(ends[status.ID]) {
				t.Errorf("%s ends %s, want %s", status.ID, status.LoginEndsAt, ends[status.ID])
			}
		}
	}
	if got := (Server{AccountRef: ref}).needs(nil); len(got) != 1 || got[0].About != "soon" {
		t.Fatalf("the person reads %+v, want the one login that ends soon", got)
	}
	for from, told := range map[string]bool{"127.0.0.1:5": true, "@": false} { // who sits at the daemon's machine, and who is on a box
		r, page := httptest.NewRequest(http.MethodGet, PeersUsageStatusPath, nil), httptest.NewRecorder()
		r.RemoteAddr = from
		Server{AccountRef: ref}.handlePeersUsageStatus(page, r)
		if strings.Contains(page.Body.String(), "sr claude addr soon") != told {
			t.Errorf("asked from %q, the page says:\n%s", from, page.Body)
		}
	}
}

// A login that the provider refused is named with the command that brings it back, off
// the row that the daemon really makes of it, and is gone once somebody signed in.
func TestALoginThatEndedIsNamedUntilSomebodySignsIn(t *testing.T) {
	const refusal = `{"error":"invalid_grant","error_description":"Refresh token not found or invalid"}`
	spent := time.Now().Add(-time.Hour).UnixMilli()
	fresh := agentclaude.CredentialInfo{AccessToken: "new-a", RefreshToken: "new-r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	signIn := func(store agentclaude.Store) error { return store.ImportProfileCredential("a", fresh) }
	for name, c := range map[string]struct {
		breaks func(agentclaude.Store) error
		do     string
	}{
		"refused": {func(store agentclaude.Store) error {
			return store.ImportProfileCredential("a", agentclaude.CredentialInfo{AccessToken: "old-a", RefreshToken: "old-r", ExpiresAt: spent})
		}, "sr claude addr a"},
		"cleared by Claude Code": {func(store agentclaude.Store) error {
			return errors.Join(signIn(store), os.WriteFile(filepath.Join(store.InstancePath("a"), ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0}}`), 0o600))
		}, "sr claude addr a"},
		"a list that is damaged is no login": {func(store agentclaude.Store) error {
			return errors.Join(signIn(store), os.WriteFile(store.ProfilesPath(), []byte("{"), 0o600))
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			store := agentclaude.Store{Dir: t.TempDir()}
			if err := c.breaks(store); err != nil {
				t.Fatal(err)
			}
			ref := &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: store, client: &http.Client{
				Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPost {
						return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(refusal))}, nil
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
				}),
			}}
			asked := func() string {
				ref.UsageStatusesFresh(context.Background())
				needs := Server{AccountRef: ref}.needs(nil)
				if len(needs) == 0 {
					return ""
				}
				return needs[0].Do
			}
			if got := asked(); got != c.do {
				t.Fatalf("the person is asked %q, want %q; the row is %+v", got, c.do, ref.UsageStatusesFresh(context.Background()))
			}
			if err := signIn(store); c.do != "" && err != nil {
				t.Fatal(err)
			}
			if got := asked(); got != "" {
				t.Fatalf("after the sign-in the person is still asked %q", got)
			}
		})
	}
}

// A daemon that has just begun has the rows of the one before it, which do not say why a
// login fails. It says that it does not know, and so nobody takes a need for done.
func TestADaemonThatHasNotReadItsAccountsSaysThatItDoesNotKnow(t *testing.T) {
	restored := AccountUsageStatus{AccountStatus: AccountStatus{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, AuthChecked: true}}
	if got := (Server{AccountRef: &AccountRef{usageStatusCache: []AccountUsageStatus{restored}}}).needs(nil); got != nil {
		t.Fatalf("it says %+v", got)
	}
	// A key whose provider does not take it reads the same, and that lasts.
	restored.AuthMode = accounts.AuthModeAPIKey
	if got := (Server{AccountRef: &AccountRef{usageStatusCache: []AccountUsageStatus{restored}}}).needs(nil); got == nil {
		t.Fatal("one API key that does not work, and it does not know what a person has to do")
	}
}
