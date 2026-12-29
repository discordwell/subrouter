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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/models"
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

// What would send this Claude Code to another account or address, and what is the
// daemon's own secret, does not come along from the shell. The names stand here
// and are not taken from the list under test, so that one missing there is seen.
func TestEnvForConfigDirFiltersInheritedClaudeRouting(t *testing.T) {
	for _, name := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_CUSTOM_HEADERS", "ANTHROPIC_UNIX_SOCKET", "ANTHROPIC_PROFILE", "ANTHROPIC_CONFIG_DIR",
		"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY", "claude_code_use_foundry",
		"SUBROUTER_ADMIN_TOKEN", "SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE", "SUBROUTER_FUTURE_SECRET", "SUBROUTER_CLOUD_CONFIG", "SUBROUTER_STATE_DIR",
	} {
		t.Setenv(name, "must-not-survive")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "/old/config")
	env := EnvForConfigDir("/new/config")
	for _, item := range env {
		if strings.Contains(item, "must-not-survive") || item == "CLAUDE_CONFIG_DIR=/old/config" {
			t.Errorf("Claude Code inherits %s", item)
		}
	}
	if !slices.Contains(env, "CLAUDE_CONFIG_DIR=/new/config") {
		t.Error("Claude Code is not told its folder")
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

	// Where ~/.codex-accounts is a link to the store, both names are one folder.
	store = Store{Dir: filepath.Join(t.TempDir(), ".subrouter", "codex")}
	if err := os.MkdirAll(store.InstancesDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	legacyRoot, _ := store.legacyInstancePath(store.InstancesDir())
	linkAliasedLegacyInstanceRoot(t, store, legacyRoot)
	if err := store.ImportProfileCredential("work", CredentialInfo{AccessToken: "access", RefreshToken: "refresh"}); err != nil {
		t.Fatal(err)
	}
	folder := store.ClaudeConfigDir("work")
	if removed, err := store.RemoveProfile("work"); !removed || err != nil {
		t.Fatalf("over a link: removed %v (%v)", removed, err)
	}
	if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("over a link the folder is still there: %v", err)
	}
}

// The keychain-dependent RemoveProfile/CleanupInstance tests live in
// keychain_seam_test.go, where a fake keychain lets them run on every OS; the
// darwin-only exec wiring is covered by keychain_darwin_exec_test.go.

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
		if fable := usage.ModelLimits()[models.Fable]; fable == nil || fable.Utilization == nil || *fable.Utilization != tc.want {
			t.Fatalf("%s: Fable meter = %+v, want %v", tc.name, fable, tc.want)
		}
	}
}

// Anthropic rejects subscription-OAuth Messages calls that do not look like
// Claude Code with a headerless 429 regardless of quota (verified live
// 2026-07-04 on a fresh Max 20x account). The probe must carry the Claude Code
// system prompt, beta tag, and client identity, or every account's fable pool
// reads as exhausted.
func TestTheDaemonsQuestionHasTheShapeOfClaudeCode(t *testing.T) {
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

	answer, err := Ask(context.Background(), server.Client(), "tok", models.Fable)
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
	if windows := answer.Windows; len(windows) != 1 || windows[0].Feature != models.Fable || windows[0].UsedPercent != 0 {
		t.Fatalf("windows = %+v, want one fresh fable window", windows)
	}
}

// Anthropic has sent the use as a fraction and as a percentage. What is neither is
// no reading, not an empty window; a refusal without a figure is a full one; and
// the other models' own weeks come along.
func TestFableUtilizationHeaders(t *testing.T) {
	const fable, opus = "Anthropic-Ratelimit-Unified-7d_Oi-", "Anthropic-Ratelimit-Unified-7d_opus-"
	for _, tc := range []struct {
		headers map[string]string
		want    float64 // -1: no reading
	}{
		{map[string]string{fable + "Status": "allowed", fable + "Utilization": "0"}, 0},
		{map[string]string{fable + "Status": "allowed", fable + "Utilization": "0.81"}, 81},
		{map[string]string{fable + "Status": "allowed", fable + "Utilization": "81"}, 81},
		{map[string]string{fable + "Status": "allowed", fable + "Utilization": "1"}, 100},
		{map[string]string{fable + "Status": "allowed", fable + "Utilization": "1e0"}, 100},
		{map[string]string{fable + "Status": "allowed", fable + "Utilization": "1.5"}, 1.5},
		{map[string]string{fable + "Status": "allowed"}, -1},
		{map[string]string{fable + "Status": "allowed", fable + "Utilization": "not-a-number"}, -1},
		{map[string]string{fable + "Status": "allowed", fable + "Utilization": "-0.1"}, -1},
		{map[string]string{fable + "Status": "allowed", fable + "Utilization": "101"}, -1},
		{map[string]string{fable + "Status": "allowed", fable + "Utilization": "NaN"}, -1},
		{map[string]string{fable + "Status": "rejected"}, 100},
		{map[string]string{opus + "Status": "rejected", opus + "Utilization": "1.0"}, 100},
	} {
		header := http.Header{}
		for key, value := range tc.headers {
			header.Set(key, value)
		}
		got := usageWindowsFromHeaders(header, time.Now())
		if tc.want < 0 && len(got) != 0 || tc.want >= 0 && (len(got) != 1 || got[0].UsedPercent != tc.want) {
			t.Errorf("%v reads as %+v, want %v", tc.headers, got, tc.want)
		}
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
