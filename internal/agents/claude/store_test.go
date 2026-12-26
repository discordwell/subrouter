package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCredentialPlanTypeUsesOnlyCredentialMetadata(t *testing.T) {
	tests := []struct {
		name       string
		credential *CredentialInfo
		want       string
	}{
		{name: "nil", want: "unknown"},
		{name: "absent", credential: &CredentialInfo{AccessToken: "secret"}, want: "unknown"},
		{name: "max normalized", credential: &CredentialInfo{SubscriptionType: " MAX "}, want: "max"},
		{name: "pro normalized", credential: &CredentialInfo{SubscriptionType: "Pro"}, want: "pro"},
		{name: "free from tier", credential: &CredentialInfo{RateLimitTier: "FREE"}, want: "free"},
		// The tier names a Max plan's multiple (PATCHES §113), with or
		// without a subscription type beside it.
		{name: "max vendor tier", credential: &CredentialInfo{RateLimitTier: "default_claude_max_20x"}, want: "max 20x"},
		{name: "max 20x", credential: &CredentialInfo{SubscriptionType: "max", RateLimitTier: "default_claude_max_20x"}, want: "max 20x"},
		{name: "max 5x", credential: &CredentialInfo{SubscriptionType: "max", RateLimitTier: "default_claude_max_5x"}, want: "max 5x"},
		{name: "max with a tier that names no multiple", credential: &CredentialInfo{SubscriptionType: "max", RateLimitTier: "default_claude_ai"}, want: "max"},
		{name: "a multiple not after max", credential: &CredentialInfo{SubscriptionType: "max", RateLimitTier: "default_20x"}, want: "max"},
		{name: "pro ignores a max tier", credential: &CredentialInfo{SubscriptionType: "pro", RateLimitTier: "default_claude_max_20x"}, want: "pro"},
		{name: "subscription wins", credential: &CredentialInfo{SubscriptionType: "max", RateLimitTier: "pro"}, want: "max"},
		{name: "vendor label", credential: &CredentialInfo{RateLimitTier: "enterprise"}, want: "enterprise"},
		{name: "unsafe vendor label", credential: &CredentialInfo{RateLimitTier: "enterprise\x1b[31m"}, want: "unknown"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.credential.PlanType(); got != test.want {
				t.Fatalf("PlanType() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestEnvForConfigDirFiltersInheritedClaudeRouting(t *testing.T) {
	for _, key := range RoutingEnvKeys() {
		t.Setenv(key, "must-not-survive")
	}
	t.Setenv("claude_code_use_foundry", "lowercase-must-not-survive")
	t.Setenv("SUBROUTER_ADMIN_TOKEN", "durable-admin-secret")
	t.Setenv("SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE", "/private/import-token")
	t.Setenv("SUBROUTER_FUTURE_SECRET", "future-secret")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", "/private/cloud-config")
	t.Setenv("SUBROUTER_STATE_DIR", "/private/state")

	seen := make(map[string]string)
	for _, item := range EnvForConfigDir("/new/config") {
		key, value, ok := strings.Cut(item, "=")
		if ok {
			seen[key] = value
		}
	}
	for _, key := range append(RoutingEnvKeys(),
		"SUBROUTER_ADMIN_TOKEN",
		"SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE",
		"SUBROUTER_FUTURE_SECRET",
		"SUBROUTER_CLOUD_CONFIG",
		"SUBROUTER_STATE_DIR",
		"claude_code_use_foundry",
	) {
		if key == "CLAUDE_CONFIG_DIR" {
			continue
		}
		if _, ok := seen[key]; ok {
			t.Fatalf("%s was inherited by Claude", key)
		}
	}
	if seen["CLAUDE_CONFIG_DIR"] != "/new/config" {
		t.Fatalf("CLAUDE_CONFIG_DIR = %q, want /new/config", seen["CLAUDE_CONFIG_DIR"])
	}
}

// Imports by several processes at once lose no entry of the registry.
func TestImportProfileCredentialSerializesRegistryAcrossProcesses(t *testing.T) {
	const processes, each = 4, 10
	if dir := os.Getenv("SUBROUTER_CLAUDE_IMPORT_DIR"); dir != "" {
		_, _ = io.ReadAll(os.Stdin) // ends once every process has been started
		for i := range each {
			name := fmt.Sprintf("%d-%d@example.com", os.Getpid(), i)
			if err := (Store{Dir: dir}).ImportProfileCredential(name, CredentialInfo{AccessToken: "access", RefreshToken: "refresh"}); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	dir := t.TempDir()
	start, gate, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer start.Close()
	commands := make([]*exec.Cmd, processes)
	for i := range commands {
		commands[i] = exec.Command(os.Args[0], "-test.run=^TestImportProfileCredentialSerializesRegistryAcrossProcesses$")
		commands[i].Env = append(os.Environ(), "SUBROUTER_CLAUDE_IMPORT_DIR="+dir)
		commands[i].Stdin = start
		if err := commands[i].Start(); err != nil {
			t.Fatal(err)
		}
	}
	gate.Close()
	for _, command := range commands {
		if err := command.Wait(); err != nil {
			t.Errorf("an importing process: %v", err)
		}
	}
	if got := len((Store{Dir: dir}).ListProfiles()); got != processes*each {
		t.Fatalf("%d profiles are registered, want %d", got, processes*each)
	}
}

// A sign-in while a renewal is in flight wins, and does not wait for it.
func TestRefreshCredentialDoesNotOverwriteANewerSignIn(t *testing.T) {
	store, profile, configDir := dueProfile(t)
	endpoint := &countingEndpoint{during: func() {
		if err := store.ImportProfileCredential(profile.Name, CredentialInfo{
			AccessToken: "signed-in-access", RefreshToken: "signed-in-refresh", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		}); err != nil {
			t.Error(err)
		}
	}}
	if _, _, err := store.RefreshCredentialIfExpired(context.Background(), endpoint.client(), profile); err != nil {
		t.Fatal(err)
	}
	stored, err := store.ReadCredential(context.Background(), configDir)
	if err != nil || stored == nil || stored.AccessToken != "signed-in-access" || stored.RefreshToken != "signed-in-refresh" {
		t.Fatalf("the store holds %+v (%v), want the new sign-in", stored, err)
	}
}

func TestImportProfileCredentialUsesPreferredRealLegacyPath(t *testing.T) {
	home := t.TempDir()
	store := Store{Dir: filepath.Join(home, ".subrouter", "codex")}
	if _, err := store.CreateProfile("work"); err != nil {
		t.Fatal(err)
	}
	legacyInstance := filepath.Join(home, ".codex-accounts", "claude", "work")
	if err := os.MkdirAll(legacyInstance, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyInstance, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"legacy-access","refreshToken":"legacy-refresh"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := store.ImportProfileCredential("work", CredentialInfo{
		AccessToken:  "imported-access",
		RefreshToken: "imported-refresh",
	}); err != nil {
		t.Fatal(err)
	}
	credential, err := store.ReadCredential(t.Context(), store.ClaudeConfigDir("work"))
	if err != nil {
		t.Fatal(err)
	}
	if credential == nil || credential.AccessToken != "imported-access" || credential.RefreshToken != "imported-refresh" {
		t.Fatalf("preferred credential was not updated: %+v", credential)
	}
}

func TestRemoveProfileRemovesPreferredRealLegacyPath(t *testing.T) {
	home := t.TempDir()
	store := Store{Dir: filepath.Join(home, ".subrouter", "codex")}
	if _, err := store.CreateProfile("work"); err != nil {
		t.Fatal(err)
	}
	canonicalInstance := store.InstancePath("work")
	if err := os.WriteFile(filepath.Join(canonicalInstance, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"copied-access","refreshToken":"copied-refresh"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyInstance := filepath.Join(home, ".codex-accounts", "claude", "work")
	if err := os.MkdirAll(legacyInstance, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyInstance, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"legacy-access","refreshToken":"legacy-refresh"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	removed, err := store.RemoveProfile("work")
	if err != nil {
		t.Fatal(err)
	}
	if !removed {
		t.Fatal("profile was not removed")
	}
	if _, err := os.Stat(legacyInstance); !os.IsNotExist(err) {
		t.Fatalf("preferred credential directory still exists: %v", err)
	}
	if _, err := os.Stat(canonicalInstance); !os.IsNotExist(err) {
		t.Fatalf("copied canonical credential directory still exists: %v", err)
	}
	recreatedInstance, err := store.CreateProfile("work")
	if err != nil {
		t.Fatal(err)
	}
	credential, err := store.ReadCredential(t.Context(), recreatedInstance)
	if err != nil {
		t.Fatal(err)
	}
	if credential != nil {
		t.Fatalf("removed credential was resurrected after same-name recreation: %+v", credential)
	}
}

// The keychain-dependent RemoveProfile/CleanupInstance tests live in
// keychain_seam_test.go, where a fake keychain lets them run on every OS; the
// darwin-only exec wiring is covered by keychain_darwin_exec_test.go.

func TestImportProfileCredentialReportsVisibleCommitOnRegistrySyncFailure(t *testing.T) {
	store := Store{Dir: filepath.Join(t.TempDir(), "claude-store")}
	installSuccessfulSecurityCommand(t)
	want := errors.New("registry directory sync unavailable")
	store.syncDirectoryForTest = func(string) error { return want }
	err := store.ImportProfileCredential("work", CredentialInfo{
		AccessToken: "access", RefreshToken: "refresh",
	})
	if !errors.Is(err, ErrProfileRegistryWriteCommitted) || !errors.Is(err, want) {
		t.Fatalf("import sync failure = %v", err)
	}
	profile, found := store.FindProfile("work")
	if !found {
		t.Fatal("committed import is invisible in the registry")
	}
	credential, readErr := store.ReadCredential(t.Context(), store.PreferredInstancePath(filepath.Join(store.InstancesDir(), profile.Dir)))
	if readErr != nil || credential == nil || credential.AccessToken != "access" || credential.RefreshToken != "refresh" {
		t.Fatalf("committed import credential = %+v, err %v", credential, readErr)
	}
}

func TestProfileRegistryMutationsReportVisibleCommitOnDirectorySyncFailure(t *testing.T) {
	want := errors.New("registry directory sync unavailable")
	assertCommitted := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ErrProfileRegistryWriteCommitted) || !errors.Is(err, want) {
			t.Fatalf("registry sync failure = %v", err)
		}
	}

	t.Run("create", func(t *testing.T) {
		store := Store{Dir: filepath.Join(t.TempDir(), "claude-store")}
		store.syncDirectoryForTest = func(string) error { return want }
		instancePath, err := store.CreateProfile("work")
		assertCommitted(t, err)
		if instancePath == "" {
			t.Fatal("committed create did not return its instance path")
		}
		if _, found := store.FindProfile("work"); !found {
			t.Fatal("committed create is invisible in the registry")
		}
	})

	t.Run("register", func(t *testing.T) {
		store := Store{Dir: filepath.Join(t.TempDir(), "claude-store")}
		_, dir, err := store.CreateTempInstance()
		if err != nil {
			t.Fatal(err)
		}
		store.syncDirectoryForTest = func(string) error { return want }
		assertCommitted(t, store.RegisterProfile("work", dir))
		if _, found := store.FindProfile("work"); !found {
			t.Fatal("committed registration is invisible in the registry")
		}
	})

	t.Run("set-active", func(t *testing.T) {
		store := Store{Dir: filepath.Join(t.TempDir(), "claude-store")}
		if _, err := store.CreateProfile("first"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateProfile("second"); err != nil {
			t.Fatal(err)
		}
		store.syncDirectoryForTest = func(string) error { return want }
		assertCommitted(t, store.SetActiveProfile("second"))
		if active := store.ActiveProfile(); active != "second" {
			t.Fatalf("visible active profile = %q, want second", active)
		}
	})
}

func TestRemoveProfileRollsForwardOnRegistrySyncFailure(t *testing.T) {
	store := Store{Dir: filepath.Join(t.TempDir(), "claude-store")}
	installSuccessfulSecurityCommand(t)
	if err := store.ImportProfileCredential("work", CredentialInfo{
		AccessToken: "access", RefreshToken: "refresh",
	}); err != nil {
		t.Fatal(err)
	}
	profile, found := store.FindProfile("work")
	if !found {
		t.Fatal("profile missing before removal")
	}
	instancePath := store.PreferredInstancePath(filepath.Join(store.InstancesDir(), profile.Dir))
	want := errors.New("registry directory sync unavailable")
	store.syncDirectoryForTest = func(string) error { return want }
	removed, err := store.RemoveProfile("work")
	if !removed || err != nil {
		t.Fatalf("sync-uncertain removal = removed %v, err %v", removed, err)
	}
	if _, found := store.FindProfile("work"); found {
		t.Fatal("sync-uncertain removal retained a visible registry entry")
	}
	if _, err := os.Lstat(instancePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sync-uncertain removal retained canonical credential: %v", err)
	}
}

func installSuccessfulSecurityCommand(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return
	}
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "security"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRemoveProfileRejectsRegistryPathsOutsideInstanceRoots(t *testing.T) {
	for _, dir := range []string{"../../outside", filepath.Join(t.TempDir(), "absolute-outside")} {
		t.Run(strings.ReplaceAll(dir, string(os.PathSeparator), "_"), func(t *testing.T) {
			root := t.TempDir()
			store := Store{Dir: filepath.Join(root, "store")}
			outside := filepath.Join(root, "outside")
			if filepath.IsAbs(dir) {
				outside = dir
			}
			if err := os.MkdirAll(outside, 0o700); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(outside, "sentinel")
			if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := store.writeProfiles(profilesFile{
				Active: "work",
				Profiles: map[string]Profile{
					"work": {Name: "work", Dir: dir},
				},
			}); err != nil {
				t.Fatal(err)
			}

			removed, err := store.RemoveProfile("work")
			if err == nil {
				t.Fatal("unsafe profile directory was accepted")
			}
			if removed {
				t.Fatal("profile with an unsafe directory was reported removed")
			}
			if _, err := os.Stat(sentinel); err != nil {
				t.Fatalf("outside sentinel was changed: %v", err)
			}
			if _, ok := store.FindProfile("work"); !ok {
				t.Fatal("unsafe profile was removed from the registry")
			}
		})
	}
}

// The renewal is asked for as Anthropic expects it of Claude Code.
func TestRefreshCredentialPostsClaudeOAuthRefresh(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.Header.Get("anthropic-beta") != oauthBetaHeader || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			t.Errorf("asked by %s with %v", r.Method, r.Header)
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		for field, want := range map[string]string{"client_id": oauthClientID, "grant_type": "refresh_token", "refresh_token": "old-refresh"} {
			if payload[field] != want {
				t.Errorf("%s = %q, want %q", field, payload[field], want)
			}
		}
		return answering(http.StatusOK, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`).Transport.RoundTrip(r)
	})}
	got, err := RefreshCredential(context.Background(), client, CredentialInfo{AccessToken: "old-access", RefreshToken: "old-refresh"})
	if err != nil || got.AccessToken != "new-access" || got.RefreshToken != "new-refresh" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// A limits[] row that does not decode, or a limits value that is not a list,
// costs only itself: the usage read that routing depends on still decodes,
// and the Fable meter comes from what did.
func TestUsageReadSurvivesDriftedLimitsRows(t *testing.T) {
	for _, tc := range []struct {
		name, limits string
		want         float64
	}{
		{"a drifted row next to the Fable row", `[{"kind":"weekly_scoped","percent":"lots","scope":{"model":{"display_name":"Fable"}}},` +
			`{"kind":"weekly_scoped","percent":30,"resets_at":null,"scope":{"model":{"display_name":"Fable"}}}]`, 30},
		// PATCHES §64: every Fable model spends the one pool.
		{"several Fable rows", `[{"kind":"weekly_scoped","percent":30,"scope":{"model":{"display_name":"Fable 5.1"}}},` +
			`{"kind":"weekly_scoped","percent":80,"scope":{"model":{"display_name":"Fable 5.2"}}},{"kind":"weekly_scoped","percent":null,"scope":{"model":{"display_name":"Fable"}}}]`, 80},
		{"limits not a list", `{"kind":"weekly_scoped"}`, 7},
		{"limits null", `null`, 7},
	} {
		var usage UsageResponse
		body := `{"seven_day":{"utilization":20,"resets_at":"2030-01-02T00:00:00Z"},"seven_day_oauth_apps":{"utilization":7,"resets_at":""},"limits":` + tc.limits + `}`
		if err := json.Unmarshal([]byte(body), &usage); err != nil {
			t.Fatalf("%s: the usage read failed: %v", tc.name, err)
		}
		if usage.SevenDay == nil {
			t.Fatalf("%s: lost the seven_day window", tc.name)
		}
		if fable := usage.FableLimit(); fable == nil || fable.Utilization == nil || *fable.Utilization != tc.want {
			t.Fatalf("%s: Fable meter = %+v, want %v", tc.name, fable, tc.want)
		}
	}
}

// Anthropic rejects subscription-OAuth Messages calls that do not look like
// Claude Code with a headerless 429 regardless of quota (verified live
// 2026-07-04 on a fresh Max 20x account). The probe must carry the Claude Code
// system prompt, beta tag, and client identity, or every account's fable pool
// reads as exhausted.
func TestFetchFableUsageWindowsSendsClaudeCodeShape(t *testing.T) {
	var gotBody string
	var gotBeta, gotUA, gotXApp string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotBeta = r.Header.Get("anthropic-beta")
		gotUA = r.Header.Get("User-Agent")
		gotXApp = r.Header.Get("x-app")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d_Oi-Status", "allowed")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d_Oi-Utilization", "0.0")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"type":"message"}`))
	}))
	defer server.Close()
	restore := messagesURL
	messagesURL = server.URL + "/v1/messages"
	defer func() { messagesURL = restore }()

	windows, err := FetchFableUsageWindows(context.Background(), server.Client(), "tok")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotBody, "You are Claude Code") {
		t.Fatalf("probe body missing Claude Code system prompt: %s", gotBody)
	}
	if !strings.Contains(gotBeta, "claude-code-") || !strings.Contains(gotBeta, oauthBetaHeader) {
		t.Fatalf("probe beta header = %q, want claude-code tag plus oauth beta", gotBeta)
	}
	if !strings.Contains(gotUA, "claude-cli") || gotXApp != "cli" {
		t.Fatalf("probe client identity = UA %q x-app %q, want claude-cli/cli", gotUA, gotXApp)
	}
	if len(windows) != 1 || windows[0].Feature != FableFeature || windows[0].UsedPercent != 0 {
		t.Fatalf("windows = %+v, want one fresh fable window", windows)
	}
}

func TestFetchFableUsageWindowsIncludesModelBuckets(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.81")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d_opus-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d_opus-Utilization", "1.0")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"type":"message"}`))
	}))
	defer server.Close()
	restore := messagesURL
	messagesURL = server.URL + "/v1/messages"
	defer func() { messagesURL = restore }()

	windows, err := FetchFableUsageWindows(context.Background(), server.Client(), "tok")
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, window := range windows {
		if window.Name == "opus-weekly" && window.UsedPercent == 100 {
			found = true
		}
	}
	if !found {
		t.Fatalf("windows = %+v, want exhausted opus-weekly bucket", windows)
	}
}

func TestFableUtilizationHeadersRejectUnknownValues(t *testing.T) {
	now := time.Now()
	for name, raw := range map[string]string{
		"missing":      "",
		"malformed":    "not-a-number",
		"negative":     "-0.1",
		"over percent": "101",
		"nan":          "NaN",
	} {
		t.Run(name, func(t *testing.T) {
			header := http.Header{}
			header.Set("Anthropic-Ratelimit-Unified-7d_Oi-Status", "allowed")
			header.Set("Anthropic-Ratelimit-Unified-7d_Oi-Utilization", raw)
			if got := usageWindowsFromFableHeaders(header, now); len(got) != 0 {
				t.Fatalf("windows = %+v, want no quota observation", got)
			}
		})
	}
}

func TestFableUtilizationHeadersAcceptFractionAndPercent(t *testing.T) {
	for raw, want := range map[string]float64{"0": 0, "0.81": 81, "81": 81, "1": 100, "1.0": 100, "1e0": 100, "1.5": 1.5} {
		header := http.Header{}
		header.Set("Anthropic-Ratelimit-Unified-7d_Oi-Status", "allowed")
		header.Set("Anthropic-Ratelimit-Unified-7d_Oi-Utilization", raw)
		got := usageWindowsFromFableHeaders(header, time.Now())
		if len(got) != 1 || got[0].UsedPercent != want {
			t.Fatalf("utilization %q = %+v, want %.0f%%", raw, got, want)
		}
	}
}

func TestFableRejectedStatusWithoutUtilizationIsExhausted(t *testing.T) {
	header := http.Header{}
	header.Set("Anthropic-Ratelimit-Unified-7d_Oi-Status", "rejected")
	got := usageWindowsFromFableHeaders(header, time.Now())
	if len(got) != 1 || got[0].UsedPercent != 100 {
		t.Fatalf("rejected header = %+v, want one exhausted window", got)
	}
}

func TestRemoveProfileWhenLegacyInstanceRootAliasesCanonicalRoot(t *testing.T) {
	home := t.TempDir()
	store := Store{Dir: filepath.Join(home, ".subrouter", "codex")}
	if err := os.MkdirAll(store.InstancesDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	legacyRoot, ok := store.legacyInstancePath(store.InstancesDir())
	if !ok {
		t.Fatal("test store did not expose legacy instance root")
	}
	// ~/.codex-accounts is a symlink to ~/.subrouter/codex on installs that
	// predate the rename, so the legacy root is a second spelling of the one
	// canonical instances directory rather than a separate location.
	linkAliasedLegacyInstanceRoot(t, store, legacyRoot)
	if err := store.ImportProfileCredential("work", CredentialInfo{AccessToken: "access", RefreshToken: "refresh"}); err != nil {
		t.Fatal(err)
	}
	profile, found := store.FindProfile("work")
	if !found {
		t.Fatal("profile missing before removal")
	}
	instancePath := filepath.Join(store.InstancesDir(), profile.Dir)
	removed, err := store.RemoveProfile("work")
	if !removed || err != nil {
		t.Fatalf("removal across an aliased legacy root = removed %v, err %v", removed, err)
	}
	if _, found := store.FindProfile("work"); found {
		t.Fatal("removed profile is still registered")
	}
	if _, err := os.Lstat(instancePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("instance directory survived removal: %v", err)
	}
}

// linkAliasedLegacyInstanceRoot makes the legacy instance root a symlink to the
// canonical store directory. Windows grants symlink creation only with
// Developer Mode or SeCreateSymbolicLinkPrivilege, so an unprivileged run there
// skips instead of failing.
func linkAliasedLegacyInstanceRoot(t *testing.T, store Store, legacyRoot string) {
	t.Helper()
	if err := os.Symlink(store.Dir, filepath.Dir(legacyRoot)); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinked legacy instance root is unavailable: %v", err)
		}
		t.Fatal(err)
	}
}
