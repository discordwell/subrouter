package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/stackauth"
)

func TestMatchNativeStackTeamRequiresSelectorForMultipleTeams(t *testing.T) {
	teams := []stackauth.Team{
		{ID: "team-a", DisplayName: "Alpha"},
		{ID: "team-b", DisplayName: "Beta"},
	}
	_, err := matchNativeStackTeam(teams, "")
	if err == nil ||
		!strings.Contains(err.Error(), "Alpha") ||
		!strings.Contains(err.Error(), "Beta") ||
		!strings.Contains(err.Error(), "--team") {
		t.Fatalf("error = %v, want available teams and --team guidance", err)
	}
	only, err := matchNativeStackTeam(teams[:1], "")
	if err != nil || only.ID != "team-a" {
		t.Fatalf("single team = %#v, %v", only, err)
	}
}

func TestHostedStorageRejectsIncompleteConfigBeforeSaving(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", configPath)
	var out bytes.Buffer
	runner := srRunner{
		program: "sr",
		store:   accounts.CodexStore{Dir: t.TempDir()},
		out:     &out,
		errOut:  &out,
	}
	err := runner.cloudStorage([]string{"hosted"})
	if err == nil || !strings.Contains(err.Error(), "run 'sr login'") {
		t.Fatalf("error = %v, want login guidance", err)
	}
	if _, statErr := os.Stat(configPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("incomplete hosted config was persisted: %v", statErr)
	}
}

func TestTeamListPersistsRotatedRefreshTokenWhenListingFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/oauth/token":
			_, _ = io.WriteString(w, `{"access_token":"rotated-access","refresh_token":"rotated-refresh"}`)
		case "/teams":
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	configPath := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", configPath)
	saveHostedTestConfig(t, configPath, broker.Config{
		TeamID: "team-a", TeamName: "Alpha", StackAPIURL: server.URL,
	})
	runner := srRunner{
		program: "sr", store: accounts.CodexStore{Dir: t.TempDir()},
		out: io.Discard, errOut: io.Discard, client: server.Client(),
	}
	if err := runner.cloudTeam(context.Background(), []string{"list"}); err == nil {
		t.Fatal("team list unexpectedly succeeded")
	}
	config, err := broker.LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if config.RefreshToken != "rotated-refresh" ||
		config.AccessToken != "rotated-access" {
		t.Fatalf("rotated tokens were not persisted: %#v", config)
	}
}

// A logout renews its session to end it, since the token that is stored may have run out. The login goes from this machine once the
// session is over, and stays, in its newest form, while that is not known.
func TestWhatALogoutLeavesHere(t *testing.T) {
	const renewed = `{"access_token":"fresh-access","refresh_token":"fresh-refresh"}`
	for _, row := range []struct {
		name                 string
		renewal, end         int
		renewalSays, endSays string
		says                 string
		left                 string // the refresh token
	}{
		{name: "it ends", renewal: http.StatusOK, renewalSays: renewed, end: http.StatusNoContent, says: "Logged out of cmux.com"},
		{name: "it had run out", renewal: http.StatusBadRequest, renewalSays: `{"code":"REFRESH_TOKEN_EXPIRED"}`, says: "already expired or revoked"},
		{name: "it was ended elsewhere", renewal: http.StatusOK, renewalSays: renewed, end: http.StatusNotFound, endSays: `{"code":"SESSION_NOT_FOUND"}`, says: "already expired or revoked"},
		{name: "the client is refused", renewal: http.StatusBadRequest, renewalSays: `{"code":"INVALID_CLIENT"}`, says: "kept so logout can be retried", left: "refresh"},
		{name: "no answer to the renewal", renewal: http.StatusServiceUnavailable, says: "kept so logout can be retried", left: "refresh"},
		{name: "no answer to the end", renewal: http.StatusOK, renewalSays: renewed, end: http.StatusServiceUnavailable, says: "refreshed local credentials were kept", left: "fresh-refresh"},
	} {
		t.Run(row.name, func(t *testing.T) {
			ends := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/auth/oauth/token":
					w.WriteHeader(row.renewal)
					_, _ = io.WriteString(w, row.renewalSays)
				case "/auth/sessions/current":
					ends++
					if r.Header.Get("X-Stack-Access-Token") != "fresh-access" || r.Header.Get("X-Stack-Refresh-Token") != "fresh-refresh" {
						t.Error("the end of the session is asked for with its old tokens")
					}
					w.WriteHeader(row.end)
					_, _ = io.WriteString(w, row.endSays)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			runner, configPath, output := newLogoutTestRunner(t, server)
			err := runner.cloudLogout(t.Context())
			said := output.String()
			if err != nil {
				said += err.Error()
			}
			if (err != nil) != (row.left != "") || !strings.Contains(said, row.says) || (ends > 0) != (row.end != 0) {
				t.Errorf("it ends with %v, asked for the end %d times, and says %q; want %q", err, ends, said, row.says)
			}
			if row.left == "" {
				assertLoggedOutConfig(t, configPath)
				return
			}
			if config, err := broker.LoadConfig(configPath); err != nil || config.RefreshToken != row.left || config.TenantKey == "" {
				t.Errorf("left here: %#v, %v; want the refresh token %q and the key", config, err, row.left)
			}
			if strings.Contains(said, "Logged out of cmux.com") {
				t.Errorf("it says that it is done: %q", said)
			}
		})
	}
}

func newLogoutTestRunner(
	t *testing.T,
	server *httptest.Server,
) (srRunner, string, *bytes.Buffer) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	configPath := filepath.Join(root, "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", configPath)
	saveHostedTestConfig(t, configPath, broker.Config{StackAPIURL: server.URL})
	output := &bytes.Buffer{}
	return srRunner{
		program: "sr",
		store: accounts.CodexStore{
			Dir: filepath.Join(root, "state", "codex", "accounts"),
		},
		out: output, errOut: output, client: server.Client(),
	}, configPath, output
}

func assertLoggedOutConfig(t *testing.T, path string) {
	t.Helper()
	config, err := broker.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if config.AccessToken != "" || config.RefreshToken != "" ||
		config.TeamID != "" || config.TeamName != "" ||
		config.HostedURL != "" || config.HostedExchangeURL != "" ||
		config.TenantKey != "" || len(config.TenantCapabilities) != 0 ||
		config.CredentialSource != broker.CredentialSourceLocal {
		t.Fatalf("config still contains hosted credentials: %#v", config)
	}
}

// With hosted storage a login is pushed to no box, whether one is named or not: its place is the store.
func TestWithHostedStorageNoLoginIsPushedToABox(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", configPath)
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	saveHostedTestConfig(t, configPath, broker.Config{})
	runner := srRunner{program: "sr", store: accounts.CodexStore{Dir: t.TempDir()}, out: io.Discard, errOut: io.Discard}
	for _, server := range []string{"", "home"} {
		if err := runner.pushClaudeProfileToServer(t.Context(), "work", server, false); err == nil || !strings.Contains(err.Error(), "hosted cmux") {
			t.Errorf("a push to %q ends with %v", server, err)
		}
	}
}

func saveHostedTestConfig(t *testing.T, path string, override broker.Config) {
	t.Helper()
	config := broker.Config{
		BaseURL: "https://cmux.com", AccessToken: "access",
		RefreshToken: "refresh", TeamID: "team-a", TeamName: "Alpha",
		CredentialSource: broker.CredentialSourceHosted,
		HostedURL:        "https://sr.cmux.dev",
		TenantKey:        "srt_0123456789abcdef0123456789abcdef",
		StackAPIURL:      "https://api.stack-auth.com/api/v1",
		StackProjectID:   "project",
		StackPublishable: "pck_test",
	}
	if override.TeamID != "" {
		config.TeamID = override.TeamID
	}
	if override.TeamName != "" {
		config.TeamName = override.TeamName
	}
	if override.StackAPIURL != "" {
		config.StackAPIURL = override.StackAPIURL
	}
	if override.CredentialSource != "" {
		config.CredentialSource = override.CredentialSource
	}
	if err := broker.SaveConfig(path, config); err != nil {
		t.Fatal(err)
	}
}
