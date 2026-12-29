package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

func saveReadyCloudConfig(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", path)
	if err := broker.SaveConfig(path, broker.Config{
		BaseURL:      "https://cmux.test",
		AccessToken:  "stack-access",
		RefreshToken: "stack-refresh",
		TeamID:       "team-a",
		TeamName:     "Team A",
	}); err != nil {
		t.Fatal(err)
	}
}

// A hosted API-key row is selected by its record ID but must display the
// account email, not the ID.
func TestUsageRowsFromHostedStatusesShowsAPIKeyEmail(t *testing.T) {
	rows := usageRowsFromHostedStatuses([]proxy.AccountUsageStatus{{AccountStatus: proxy.AccountStatus{
		ID: "acct-1", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Email: "ops@x.com", AuthValid: true}}})
	if len(rows) != 1 || rows[0].email != "acct-1" {
		t.Fatalf("usage rows = %#v", rows)
	}
	if got := displayUsageAccountName(rows[0]); got != "ops@x.com" {
		t.Fatalf("display account = %q, want ops@x.com", got)
	}
}

// A Codex launch goes to this machine's daemon, which takes the chat to its box, or to the hosted cmux, or where it is told.
func TestWhereACodexLaunchGoes(t *testing.T) {
	local := healthServer(t, 200).URL + "/v1"
	for name, c := range map[string]struct {
		hosted     bool
		team       bool
		env        map[string]string
		want, says string
		own        bool
	}{
		"nothing said":                       {want: local, own: true},
		"SUBROUTER_SERVER is for an account": {env: map[string]string{"SUBROUTER_SERVER": "team"}, want: local, own: true},
		"a box is named":                     {env: map[string]string{"SUBROUTER_CODEX_SERVER": "team"}, says: "an agent runs on this machine's daemon"},
		"hosted":                             {hosted: true, want: "https://hosted.example/t/" + testTenantKey + "/v1"},
		"hosted, and here for once":          {hosted: true, env: map[string]string{"SUBROUTER_CODEX_SERVER": "local"}, want: local, own: true},
		"a URL":                              {env: map[string]string{"SUBROUTER_CODEX_BASE_URL": "https://other.example/v1"}, want: "https://other.example/v1"},
		"a team's logins":                    {team: true, want: local, own: true},
		"a team's logins, and a URL":         {team: true, env: map[string]string{"SUBROUTER_CODEX_BASE_URL": "https://other.example/v1"}, says: "team credentials"},
		"a URL in the clear":                 {env: map[string]string{"SUBROUTER_CODEX_BASE_URL": "http://203.0.113.5:1/v1"}, says: "must use HTTPS"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(t.TempDir(), "cloud.json"))
			for _, variable := range []string{"SUBROUTER_SERVER", "SUBROUTER_CODEX_SERVER", "SUBROUTER_CODEX_BASE_URL"} {
				t.Setenv(variable, c.env[variable])
			}
			t.Setenv("SUBROUTER_LOCAL_BASE_URL", local)
			if c.hosted {
				launchOnHosted(t, "https://hosted.example")
			}
			if c.team {
				saveReadyCloudConfig(t)
			}
			got, own, err := codexTarget(io.Discard)
			if got != c.want || own != c.own || (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
				t.Errorf("%q (own %v), %v; want %q (own %v) %q", got, own, err, c.want, c.own, c.says)
			}
		})
	}
}

func TestTheMachinesTokenGoesToItsOwnDaemonAlone(t *testing.T) {
	putFile(t, config.PathIn(settingsHome(t)), `{"token":"own-token"}`)
	if token := clientTokenFor(localBaseURL()); token != "own-token" {
		t.Fatalf("the own daemon is shown %q", token)
	}
	for _, other := range []string{"https://attacker.example/v1", "http://127.0.0.1:9/v1"} {
		if token := clientTokenFor(other); token != "" {
			t.Fatalf("%s is shown the token", other)
		}
	}
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "https://attacker.example/v1")
	if token := clientTokenFor("https://attacker.example/v1"); token != "" {
		t.Fatal("an address that is not on this machine is shown the token")
	}
}

func TestStorageLocalUsesLocalAccountsInsteadOfCloudOrLegacyRemote(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", path)
	if err := broker.SaveConfig(path, broker.Config{
		BaseURL:      "https://cmux.test",
		AccessToken:  "stack-access",
		RefreshToken: "stack-refresh",
		TeamID:       "team-a",
		TeamName:     "Team A",
	}); err != nil {
		t.Fatal(err)
	}

	remoteRequests := atomic.Int32{}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		remoteRequests.Add(1)
		http.Error(w, "legacy remote must not be called", http.StatusInternalServerError)
	}))
	defer remote.Close()

	store := accounts.CodexStore{Dir: t.TempDir()}
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "local@example.com",
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth:    testCodexAuth("local@example.com", "acct_local"),
	}); err != nil {
		t.Fatal(err)
	}
	boxesHere(t, config.Box{Name: "team", Address: remote.URL, AdminToken: "box-token"})

	var out bytes.Buffer
	runner := srRunner{
		program: "sr",
		store:   store,
		out:     &out,
		errOut:  &out,
		client:  remote.Client(),
	}
	if err := runner.run(context.Background(), []string{"storage", "local"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runner.run(context.Background(), []string{"list"}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "local@example.com") {
		t.Fatalf("local storage did not list the local account:\n%s", got)
	}
	if strings.Contains(got, "Server: team") || remoteRequests.Load() != 0 {
		t.Fatalf("local storage contacted the legacy server (%d requests):\n%s", remoteRequests.Load(), got)
	}
}

func TestRecoveryCommandsSurviveMalformedCloudConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	configPath := filepath.Join(t.TempDir(), "cloud.json")
	if err := os.WriteFile(configPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_CLOUD_CONFIG", configPath)
	local := healthServer(t, http.StatusOK)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", local.URL+"/v1")

	store := accounts.CodexStore{Dir: t.TempDir()}
	var out bytes.Buffer
	runner := srRunner{
		program: "sr",
		store:   store,
		in:      strings.NewReader(""),
		out:     &out,
		errOut:  &out,
		client:  local.Client(),
	}
	if err := runner.run(context.Background(), []string{"help", "all"}); err != nil {
		t.Fatalf("help: %v", err)
	}
	if !strings.Contains(out.String(), "sr login") {
		t.Fatalf("help output missing recovery command:\n%s", out.String())
	}
	out.Reset()
	if err := runner.run(context.Background(), []string{"cleanup"}); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	out.Reset()
	if err := runner.run(context.Background(), []string{"doctor"}); err == nil {
		t.Fatal("doctor unexpectedly passed a malformed config")
	}
	if !strings.Contains(out.String(), "credential storage") {
		t.Fatalf("doctor did not diagnose the malformed config:\n%s", out.String())
	}
	out.Reset()
	if err := runner.run(
		context.Background(),
		[]string{"storage", "local"},
	); err != nil {
		t.Fatalf("storage local recovery: %v", err)
	}
	recoveredConfig, err := broker.LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load recovered config: %v", err)
	}
	if recoveredConfig.EffectiveCredentialSource() !=
		broker.CredentialSourceLocal {
		t.Fatal("storage local did not replace the malformed config")
	}

	if err := os.WriteFile(configPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, recovered, err := loadCloudConfigForLogin(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !recovered || config.BaseURL != broker.DefaultBaseURL {
		t.Fatalf("login recovery = (%+v, %v), want a fresh default config", config, recovered)
	}
}

func TestDirectCloudAPIKeyCanBeRepairedWithoutLocalCredential(t *testing.T) {
	target := broker.SharedAccount{
		ID:    "anthropic-key-a",
		Kind:  "anthropic-apikey",
		Label: "shared production key",
	}
	var prompts bytes.Buffer
	upload, err := replacementUploadForSharedAccount(
		&target,
		nil,
		strings.NewReader("sk-ant-replacement\n"),
		&prompts,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := upload["provider"]; got != "anthropic-apikey" {
		t.Fatalf("provider = %v", got)
	}
	if got := upload["label"]; got != target.Label {
		t.Fatalf("label = %v, want %q", got, target.Label)
	}
	if got := upload["apiKey"]; got != "sk-ant-replacement" {
		t.Fatalf("api key = %v", got)
	}
	if strings.Contains(prompts.String(), "sk-ant-replacement") {
		t.Fatal("replacement credential was echoed to output")
	}
}

// A key of Anthropic that is given as one of OpenAI goes nowhere, whether an account is added or repaired.
func TestAKeyOfTheOtherProviderGoesNowhere(t *testing.T) {
	vault := &fakeVault{}
	runner := srRunner{program: "sr", in: strings.NewReader("work\nsk-ant-secret\n"), out: io.Discard, errOut: io.Discard}
	added := runner.hostedAPIKeyAdd(t.Context(), vault.start(t), "openai-key")
	_, repaired := replacementUploadForSharedAccount(
		&broker.SharedAccount{ID: "openai-key-a", Kind: "openai-apikey", Label: "production"}, nil, strings.NewReader("sk-ant-secret\n"), io.Discard)
	for what, err := range map[string]error{"add": added, "repair": repaired} {
		if err == nil || !strings.Contains(err.Error(), "Anthropic") {
			t.Errorf("%s: %v, want it to say that the key is Anthropic's", what, err)
		}
	}
	if labels := vault.uploadedLabels(); len(labels) != 0 {
		t.Errorf("uploaded %v", labels)
	}
}

func TestClaudeSettingsChildEnvironmentContainsNoRoutingSecrets(t *testing.T) {
	env := claudeSettingsChildEnvironment([]string{
		"PATH=/usr/bin",
		"ANTHROPIC_BASE_URL=https://remote.example",
		"ANTHROPIC_AUTH_TOKEN=old-token",
		"ANTHROPIC_API_KEY=sk-ant-secret",
		"ANTHROPIC_CUSTOM_HEADERS=X-Subrouter-Agent: stale",
		"CLAUDE_CODE_USE_BEDROCK=1",
		"CLAUDE_CONFIG_DIR=/personal/profile",
		"SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE=/private/import-token",
		"SUBROUTER_FUTURE_KEY=future-secret",
		"SUBROUTER_CLOUD_CONFIG=/private/cloud-config",
		"SUBROUTER_STATE_DIR=/private/state",
	}, "http://127.0.0.1:31415/v1", "/isolated/profile")
	joined := strings.Join(env, "\n")
	for _, banned := range []string{
		"https://remote.example",
		"old-token",
		"sk-ant-secret",
		"X-Subrouter-Agent: stale",
		"CLAUDE_CODE_USE_BEDROCK",
		"ANTHROPIC_BASE_URL=",
		"ANTHROPIC_AUTH_TOKEN=",
		"ANTHROPIC_CUSTOM_HEADERS=",
		"/personal/profile",
		"/private/import-token",
		"future-secret",
		"/private/cloud-config",
		"/private/state",
	} {
		if strings.Contains(joined, banned) {
			t.Fatalf("settings-routed Claude env retained %q:\n%s", banned, joined)
		}
	}
	for _, want := range []string{
		"PATH=/usr/bin",
		"CLAUDE_CONFIG_DIR=/isolated/profile",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("settings-routed Claude env missing %q:\n%s", want, joined)
		}
	}
}

func TestCloudCodexUsesAuthenticatedLocalProvider(t *testing.T) {
	args := codexArgsWithLocalProxyToken(
		[]string{"exec", "hello"},
		"http://127.0.0.1:31415/v1",
		"",
		"",
		"stack-local-token",
	)
	joined := strings.Join(args, "\n")
	for _, want := range []string{
		`model_provider="subrouter"`,
		`model_providers.subrouter.env_key="SUBROUTER_CODEX_DUMMY_API_KEY"`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("cloud Codex args missing %q:\n%s", want, joined)
		}
	}
}

func TestUserSystemdUnitIsCloudConfigured(t *testing.T) {
	t.Setenv(
		"SUBROUTER_CLOUD_CONFIG",
		"/home/alice/private/subrouter-team.json",
	)
	unit, err := renderUserSystemdUnit(
		"/home/alice",
		"/home/alice/.local/bin/subrouter",
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`--cloud-config "/home/alice/private/subrouter-team.json"`,
		`BindReadOnlyPaths="/home/alice/private/subrouter-team.json"`,
		"ProtectHome=read-only",
		`"-/home/alice/.codex-accounts"`,
		"UMask=0077",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit missing %q:\n%s", want, unit)
		}
	}
}

func TestUserSystemdUnitQuotesPathsWithSystemdSpecialCharacters(t *testing.T) {
	home := `/home/Alice % "Ops"\station`
	configPath := home + `/private/team config.json`
	t.Setenv("SUBROUTER_CLOUD_CONFIG", configPath)

	unit, err := renderUserSystemdUnit(
		home,
		home+`/.local/bin/subrouter`,
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`Environment="HOME=/home/Alice %% \"Ops\"\\station"`,
		`ExecStart="/home/Alice %% \"Ops\"\\station/.local/bin/subrouter" supervise --control-socket "/home/Alice %% \"Ops\"\\station/.subrouter/supervisor.sock"`,
		`--cloud-config "/home/Alice %% \"Ops\"\\station/private/team config.json"`,
		`ReadWritePaths="/home/Alice %% \"Ops\"\\station/.subrouter"`,
		`BindReadOnlyPaths="/home/Alice %% \"Ops\"\\station/private/team config.json"`,
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit missing quoted path %q:\n%s", want, unit)
		}
	}
}

// What may go to a vault are logins of this program alone, and keys that the vault can lend.
func TestWhichLoginsMayLeaveThisMachine(t *testing.T) {
	// ~/.claude is read too, and on a Mac the keychain through `security`, which is not on this PATH.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	store := accounts.CodexStore{Dir: t.TempDir()}
	key := func(value string) accounts.CodexAuthFile {
		return accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: value}
	}
	for _, account := range []accounts.StoredCodexAccount{
		{Email: "shared@example.com", OAuthCredentialOrigin: accounts.CodexOAuthOriginInteractiveImport, Auth: testCodexAuth("shared@example.com", "shared")},
		{Email: "isolated@example.com", OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin, Auth: testCodexAuth("isolated@example.com", "isolated")},
		{Email: "apikey:openai", Provider: accounts.ProviderCodex, Auth: key("sk-openai")},
		{Email: "claude:anthropic", Provider: accounts.ProviderClaude, Auth: key("sk-ant-anthropic")},
		{Email: "kimi:work", Provider: accounts.ProviderKimi, Auth: key("sk-kimi")},
		{Email: "zai:work", Provider: accounts.ProviderZAI, Auth: key("sk-zai")},
	} {
		if err := store.SaveStored(account); err != nil {
			t.Fatal(err)
		}
	}
	uploads, err := localAccountUploads(t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, upload := range uploads {
		got[upload.label] = upload.body["provider"]
		if origin := upload.body["oauthCredentialOrigin"]; upload.label == "isolated@example.com" && origin != string(accounts.CodexOAuthOriginIsolatedServerLogin) {
			t.Errorf("the vault is told that the login comes from %v", origin)
		}
	}
	if want := map[string]any{"isolated@example.com": "codex", "apikey:openai": "openai-apikey", "claude:anthropic": "anthropic-apikey"}; !reflect.DeepEqual(got, want) {
		t.Errorf("what may go is %v, want %v", got, want)
	}
}

func TestSelectLocalAccountUploadRequiresOneExactCanary(t *testing.T) {
	uploads := []localAccountUpload{
		{kind: "codex", label: "alice@example.com"},
		{kind: "claude", label: "alice@example.com"},
		{kind: "codex", label: "bob@example.com"},
	}

	selected, err := selectLocalAccountUpload(uploads, "codex:alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 1 ||
		selected[0].kind != "codex" ||
		selected[0].label != "alice@example.com" {
		t.Fatalf("selected = %+v", selected)
	}

	if _, err := selectLocalAccountUpload(uploads, "alice@example.com"); err == nil {
		t.Fatal("same-label accounts across providers must be ambiguous")
	}
	if _, err := selectLocalAccountUpload(uploads, "missing"); err == nil {
		t.Fatal("missing selector unexpectedly matched an account")
	}
}

func TestClaudeSettingsChildEnvironmentEnablesToolSearch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		environ []string
		baseURL string
		want    string
	}{
		{name: "proxy route opts in", baseURL: "http://127.0.0.1:31415", want: "true"},
		{name: "user choice wins", environ: []string{"ENABLE_TOOL_SEARCH=auto:5"}, baseURL: "http://127.0.0.1:31415", want: "auto:5"},
		{name: "direct profile untouched", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := claudeSettingsChildEnvironment(append([]string{"PATH=/usr/bin"}, tc.environ...), tc.baseURL, "/isolated/profile")
			if got := envValue(env, claudeToolSearchEnv); got != tc.want {
				t.Fatalf("%s = %q, want %q in %v", claudeToolSearchEnv, got, tc.want, env)
			}
		})
	}
}

// Three faults of a machine that uses, or used, the hosted cmux (found 2026-12-23, repaired 2026-12-29).

// A cloud.json that says hosted and has no key stopped each command and the daemon, and nothing said what mends it.
func TestABrokenHostedLoginSaysWhatMendsIt(t *testing.T) {
	home := sandboxHostConfig(t)
	putFile(t, filepath.Join(home, "cloud.json"), `{"version":1,"baseUrl":"https://cmux.com","credentialSource":"hosted"}`)
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out}
	daemon := &worker{}
	if err := daemon.readFlags(nil); err != nil {
		t.Fatal(err)
	}
	for what, err := range map[string]error{"sr list": runner.run(t.Context(), []string{"list"}), "the daemon": daemon.readProxyToken()} {
		if err == nil || !strings.Contains(err.Error(), "sr storage local") {
			t.Errorf("%s: %v", what, err)
		}
	}
	if err := runner.run(t.Context(), []string{"storage", "local"}); err != nil {
		t.Fatalf("sr storage local: %v", err)
	}
	if err := runner.run(t.Context(), []string{"list"}); err != nil {
		t.Errorf("sr list after that: %v", err)
	}
}

// `sr logout` with nobody signed in wrote four addresses into the person's own Codex config and restarted the daemon, which cuts the
// agents that run.
func TestLogoutWithNobodySignedInChangesNothing(t *testing.T) {
	home := sandboxHostConfig(t)
	path := filepath.Join(home, ".codex", "config.toml")
	const own = "model = \"gpt-test\"\n"
	putFile(t, path, own)
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(t.Context(), []string{"logout"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != own {
		t.Errorf("~/.codex/config.toml is now:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(home, "cloud.json")); err == nil {
		t.Error("a cloud.json was begun")
	}
}

// The machine's daemon asks its own programs for the token of config.json, and these three commands sent none.
func TestAzureAndOpenAICommandsShowTheMachinesToken(t *testing.T) {
	putFile(t, config.PathIn(settingsHome(t)), `{"token":"own-token"}`)
	var asked []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_subrouter/health" {
			_, _ = io.WriteString(w, `{"codex_provider_selection":true}`)
			return
		}
		asked = append(asked, r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, `{"object":"response"}`)
	}))
	defer daemon.Close()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", daemon.URL+"/v1")
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(t.Context(), []string{"az", "test"}); err != nil || !slices.Equal(asked, []string{"Bearer own-token"}) {
		t.Errorf("sr az test: %v, showed %q", err, asked)
	}
	if runtime.GOOS == "windows" {
		return
	}
	seen, codex := filepath.Join(t.TempDir(), "seen"), filepath.Join(t.TempDir(), "codex")
	putFile(t, codex, "#!/bin/sh\nprintf '%s\\n' \"$SUBROUTER_CODEX_DUMMY_API_KEY\" \"$@\" > "+seen+"\n")
	if err := os.Chmod(codex, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_CODEX_BIN", codex)
	for _, provider := range []string{"az", "oai"} {
		if err := runner.run(t.Context(), []string{provider, "codex", "hello"}); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(seen)
		if token, args, _ := strings.Cut(string(got), "\n"); token != "own-token" || !strings.Contains(args, `env_key="SUBROUTER_CODEX_DUMMY_API_KEY"`) || strings.Contains(args, "own-token") {
			t.Errorf("sr %s codex starts Codex with the token %q and\n%s", provider, token, args)
		}
	}
}
