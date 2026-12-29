package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/tenant"
)

// fakeVault stands in for the hosted team vault. It records every upload so a
// test can assert exactly how many credentials left this machine.
type fakeVault struct {
	mu       sync.Mutex
	uploads  []broker.AccountUpload
	existing []broker.SharedAccount
	refuses  bool // every upload
}

func (v *fakeVault) start(t *testing.T) *broker.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/subrouter/accounts":
			v.mu.Lock()
			defer v.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"accounts": v.existing})
		case r.Method == http.MethodPost && r.URL.Path == "/api/subrouter/accounts":
			var upload broker.AccountUpload
			if err := json.NewDecoder(r.Body).Decode(&upload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			v.mu.Lock()
			defer v.mu.Unlock()
			if v.refuses {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			v.uploads = append(v.uploads, upload)
			label, _ := upload["label"].(string)
			kind, _ := upload["provider"].(string)
			shared := broker.SharedAccount{
				ID:    fmt.Sprintf("shared-%d", len(v.uploads)),
				Kind:  kind,
				Label: label,
			}
			v.existing = append(v.existing, shared)
			_ = json.NewEncoder(w).Encode(map[string]any{"account": shared})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return broker.NewClient(broker.Config{
		BaseURL:          server.URL,
		AccessToken:      "vault-access",
		RefreshToken:     "vault-refresh",
		TeamID:           "team-1",
		CredentialSource: broker.CredentialSourceTeam,
	})
}

func (v *fakeVault) uploadedLabels() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	labels := make([]string, 0, len(v.uploads))
	for _, upload := range v.uploads {
		label, _ := upload["label"].(string)
		labels = append(labels, label)
	}
	return labels
}

// importRunner builds a runner over a temp store seeded with OAuth credentials.
// HOME is redirected so the test cannot restart or inspect the real daemon.
func importRunner(t *testing.T, emails ...string) (srRunner, *bytes.Buffer, accounts.CodexStore) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir()}
	for _, email := range emails {
		if err := store.SaveStored(accounts.StoredCodexAccount{
			Email:                 email,
			Provider:              accounts.ProviderCodex,
			OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin,
			AddedAt:               time.Now().UTC().Format(time.RFC3339),
			Auth: accounts.CodexAuthFile{Tokens: &accounts.CodexTokens{
				AccessToken:  "access-" + email,
				RefreshToken: "refresh-" + email,
				IDToken:      "id-" + email,
			}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	return srRunner{program: "sr", store: store, out: &out, errOut: &out}, &out, store
}

func activeLabels(t *testing.T, store accounts.CodexStore) []string {
	t.Helper()
	stored, err := store.ListStored()
	if err != nil {
		t.Fatal(err)
	}
	labels := make([]string, 0, len(stored))
	for _, item := range stored {
		labels = append(labels, item.Email)
	}
	return labels
}

func migratedRecordExists(t *testing.T, store accounts.CodexStore, email string) bool {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(store.Dir, accounts.MigratedDirName, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range matches {
		if strings.Contains(filepath.Base(path), strings.ReplaceAll(email, "+", "_")) {
			return true
		}
	}
	return false
}

// Uploading one credential must upload exactly that one, hand over only that
// one, and leave the rest of the store refreshable here.
func TestImportOnlyUploadsAndHandsOverASingleCredential(t *testing.T) {
	runner, out, store := importRunner(t, "one@example.com", "two@example.com")
	vault := &fakeVault{}
	client := vault.start(t)

	if err := runner.cloudAccountImport(
		context.Background(), client, []string{"--only", "one@example.com"},
	); err != nil {
		t.Fatalf("import --only: %v\n%s", err, out.String())
	}

	if labels := vault.uploadedLabels(); len(labels) != 1 || labels[0] != "one@example.com" {
		t.Fatalf("uploaded %v, want exactly [one@example.com]", labels)
	}
	active := activeLabels(t, store)
	if len(active) != 1 || active[0] != "two@example.com" {
		t.Fatalf("active store = %v, want only two@example.com", active)
	}
	if !migratedRecordExists(t, store, "one@example.com") {
		t.Error("no rollback record for the handed-over credential")
	}
	if migratedRecordExists(t, store, "two@example.com") {
		t.Error("an untouched credential was handed over")
	}
}

// The bulk path uploads every credential and leaves nothing refreshable here,
// which is what stops this machine and the vault from rotating the same chains.
func TestImportAllUploadsAndHandsOverEveryCredential(t *testing.T) {
	runner, out, store := importRunner(t, "one@example.com", "two@example.com", "three@example.com")
	vault := &fakeVault{}
	client := vault.start(t)

	if err := runner.cloudAccountImport(context.Background(), client, []string{"--all", "--dry-run"}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if uploaded, active := vault.uploadedLabels(), activeLabels(t, store); len(uploaded) != 0 || len(active) != 3 || !strings.Contains(out.String(), "would be uploaded") {
		t.Fatalf("a dry run uploaded %v, left %v here, and says:\n%s", uploaded, active, out.String())
	}

	if err := runner.cloudAccountImport(
		context.Background(), client, []string{"--all", "--yes"},
	); err != nil {
		t.Fatalf("import --all --yes: %v\n%s", err, out.String())
	}

	if labels := vault.uploadedLabels(); len(labels) != 3 {
		t.Fatalf("uploaded %v, want 3", labels)
	}
	if active := activeLabels(t, store); len(active) != 0 {
		t.Fatalf("active store still holds %v; this machine would keep refreshing them", active)
	}
	for _, email := range []string{"one@example.com", "two@example.com", "three@example.com"} {
		if !migratedRecordExists(t, store, email) {
			t.Errorf("no rollback record for %s", email)
		}
	}
	if !strings.Contains(out.String(), "this machine no longer has them") {
		t.Errorf("output does not state the ownership change:\n%s", out.String())
	}
}

// A Claude refresh token is good once. Until 2026-12-29 the import copied it, so the vault and this machine renewed one login, and
// it took the person's own ~/.claude too, which signed plain `claude` out at the vault's first renewal.
func TestImportMovesAClaudeLoginAndLeavesThePersonsOwn(t *testing.T) {
	const own = `{"claudeAiOauth":{"accessToken":"home-access","refreshToken":"home-refresh"}}`
	signedIn := time.Now().Add(25 * 24 * time.Hour).UnixMilli() // and so ends then
	setup := func(t *testing.T) (srRunner, *bytes.Buffer, claude.Store, string) {
		runner, out, _ := importRunner(t)
		launchOnHosted(t, "https://sr.cmux.com")
		withoutEnvForTest(t, "CLAUDECODE")
		withoutEnvForTest(t, "ENABLE_TOOL_SEARCH")
		withoutEnvForTest(t, "CLAUDE_CONFIG_DIR")
		home := filepath.Join(os.Getenv("HOME"), ".claude")
		putFile(t, filepath.Join(home, ".credentials.json"), own)
		store := claude.DefaultStore()
		for name, login := range map[string]string{
			"work":  fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"work-access","refreshToken":"work-refresh","refreshTokenExpiresAt":%d}}`, signedIn),
			"token": fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"a-setup-token","expiresAt":%d}}`, time.Now().Add(time.Hour).UnixMilli()),
		} {
			if _, err := store.CreateProfile(name); err != nil {
				t.Fatal(err)
			}
			putFile(t, filepath.Join(store.ClaudeConfigDir(name), ".credentials.json"), login)
		}
		return runner, out, store, home
	}
	holds := func(store claude.Store, name string) bool {
		login, err := store.ReadCredential(t.Context(), store.ClaudeConfigDir(name))
		return err == nil && login != nil && login.AccessToken != ""
	}
	t.Run("all", func(t *testing.T) {
		runner, out, store, home := setup(t)
		vault := &fakeVault{}
		if err := runner.cloudAccountImport(t.Context(), vault.start(t), []string{"--all", "--yes"}); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if labels := vault.uploadedLabels(); !slices.Equal(labels, []string{"token", "work"}) {
			t.Fatalf("uploaded %q", labels)
		}
		if holds(store, "work") || !holds(store, "token") {
			t.Errorf("here are still work %v, token %v; a login with a refresh token moves, a setup token is copied", holds(store, "work"), holds(store, "token"))
		}
		if left, _ := os.ReadFile(filepath.Join(home, ".credentials.json")); string(left) != own {
			t.Errorf("the person's own login is now %s", left)
		}
		if _, err := os.Stat(filepath.Join(home, "settings.json")); err == nil {
			t.Error("the import wrote settings for the person's own Claude Code")
		}
		routed, _ := os.ReadFile(filepath.Join(store.ClaudeConfigDir("token"), "settings.json"))
		if !strings.Contains(string(routed), "https://sr.cmux.com/t/"+testTenantKey) || !strings.Contains(string(routed), "ENABLE_TOOL_SEARCH") {
			t.Errorf("the profile of the setup token is not routed: %s", routed)
		}
	})
	// An import that broke off, and is run again. By then the vault has a login of that name: this one, whose answer was lost, or a
	// teammate's. Until 2026-12-29 the name was enough, so in the second case the login was deleted here and was nowhere.
	for _, row := range []struct {
		name       string
		lands      bool   // the upload that broke off
		teammate   int64  // when the login ends that a teammate adds under the name, 0 for none
		older      bool   // the vault knows no end dates
		goes, ends bool   // the login leaves here, and the move is over
		there      string // the login in the vault
	}{
		{name: "an answer that is lost", lands: true, goes: true, there: "work-access"},
		{name: "an upload that never arrived", goes: true, there: "work-access"},
		{name: "a teammate's login of that name", teammate: signedIn + 1, ends: true, there: "teammates"},
		{name: "one that ends earlier", teammate: signedIn - 1, ends: true, there: "teammates"},
		{name: "a vault that cannot tell", lands: true, older: true, there: "work-access"},
	} {
		t.Run(row.name, func(t *testing.T) {
			runner, out, store, _ := setup(t)
			registry := tenant.NewRegistry(t.TempDir())
			team, key, err := registry.Create("team")
			if err != nil {
				t.Fatal(err)
			}
			multi := &proxy.MultiTenant{Registry: registry, Base: proxy.Server{Transport: srRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("no provider here")
			})}}
			vault := multi.Handler(multi.Base.Handler())
			var breaks, broken atomic.Bool
			breaks.Store(true)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if broken.Load() { // the line is down since the upload
					panic(http.ErrAbortHandler)
				}
				if r.Method == http.MethodPost && breaks.Load() {
					body, _ := io.ReadAll(r.Body)
					if row.older && strings.Contains(string(body), "refreshTokenExpiresAt") {
						http.Error(w, "invalid JSON body", http.StatusBadRequest)
						return
					}
					r.Body = io.NopCloser(bytes.NewReader(body))
					if row.lands {
						vault.ServeHTTP(httptest.NewRecorder(), r)
					}
					broken.Store(true)
					panic(http.ErrAbortHandler)
				}
				vault.ServeHTTP(w, r)
			}))
			defer server.Close()
			client := broker.NewClient(broker.Config{AccessToken: "a", RefreshToken: "r", TeamID: "team", CredentialSource: broker.CredentialSourceHosted, HostedURL: server.URL, TenantKey: key})
			again := []string{"--only", "claude:work"}
			if err := runner.cloudAccountImport(t.Context(), client, again); err == nil {
				t.Fatalf("calibration: the import heard no answer and says it is done:\n%s", out)
			}
			breaks.Store(false)
			broken.Store(false)
			if row.teammate != 0 {
				if _, err := client.UploadAccount(t.Context(), broker.AccountUpload{"provider": "claude", "label": "work", "claudeAiOauth": map[string]any{
					"accessToken": "teammates", "refreshToken": "teammates", "refreshTokenExpiresAt": row.teammate}}); err != nil {
					t.Fatal(err)
				}
			}
			err = runner.cloudAccountImport(t.Context(), client, again)
			if (err == nil) != row.goes || holds(store, "work") == row.goes {
				t.Errorf("the second import ends with %v, and the login is still here: %v; want it gone: %v\n%s", err, holds(store, "work"), row.goes, out)
			}
			if profile, _ := store.FindProfile("work"); !row.goes && (profile.MovingTo == "") != row.ends {
				t.Errorf("the login that stays is marked as moving to %q; want the move to be over: %v", profile.MovingTo, row.ends)
			}
			at := claude.Store{Dir: filepath.Join(registry.Dir(team.ID), "codex")}
			if login, err := at.ReadCredential(t.Context(), at.ClaudeConfigDir("work")); err != nil || login.AccessToken != row.there {
				t.Errorf("the vault has %+v, %v; want the login %s", login, err, row.there)
			}
		})
	}
	t.Run("a vault that takes nothing", func(t *testing.T) {
		runner, out, store, _ := setup(t)
		if err := runner.cloudAccountImport(t.Context(), (&fakeVault{refuses: true}).start(t), []string{"--only", "claude:work"}); err == nil {
			t.Fatalf("nothing was taken, and the import says it is done:\n%s", out)
		}
		if profile, _ := store.FindProfile("work"); profile.MovingTo != "" || !holds(store, "work") {
			t.Errorf("the login that stays is marked as moving to %q, and is here: %v", profile.MovingTo, holds(store, "work"))
		}
	})
}

// A bulk import without --yes must refuse rather than uploading everything on a
// typo, and must change nothing.
func TestImportAllRequiresConfirmation(t *testing.T) {
	runner, _, store := importRunner(t, "one@example.com", "two@example.com")
	vault := &fakeVault{}
	client := vault.start(t)

	if err := runner.cloudAccountImport(
		context.Background(), client, []string{"--all"},
	); err == nil {
		t.Fatal("bulk import proceeded without --yes")
	}
	if labels := vault.uploadedLabels(); len(labels) != 0 {
		t.Fatalf("uploaded %v despite refusing", labels)
	}
	if active := activeLabels(t, store); len(active) != 2 {
		t.Fatalf("active store = %v, want both credentials untouched", active)
	}
}

// Re-running an import must not upload a second copy of a credential the vault
// already holds, or the vault accumulates duplicate chains for one account.
func TestImportSkipsCredentialsTheVaultAlreadyHas(t *testing.T) {
	runner, out, store := importRunner(t, "one@example.com")
	vault := &fakeVault{existing: []broker.SharedAccount{
		{ID: "shared-existing", Kind: "codex", Label: "one@example.com"},
	}}
	client := vault.start(t)

	if err := runner.cloudAccountImport(
		context.Background(), client, []string{"--all", "--yes"},
	); err != nil {
		t.Fatalf("import: %v", err)
	}
	if labels := vault.uploadedLabels(); len(labels) != 0 {
		t.Fatalf("uploaded %v, want none: the vault already has it", labels)
	}
	if !strings.Contains(out.String(), "already shared") {
		t.Errorf("output did not explain the skip:\n%s", out.String())
	}
	if active := activeLabels(t, store); len(active) != 1 {
		t.Fatalf("a skipped credential was handed over anyway: %v", active)
	}
}
