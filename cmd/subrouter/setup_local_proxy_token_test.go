package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
	"github.com/discordwell/subrouter/internal/config"
)

// readClaudeEnv returns the env block setup wrote, so a test can assert on the
// two variables that decide whether Claude Code can reach the daemon at all.
func readClaudeEnv(t *testing.T, settingsPath string) map[string]any {
	t.Helper()
	body, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read %s: %v", settingsPath, err)
	}
	var settings map[string]any
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatalf("parse %s: %v", settingsPath, err)
	}
	env, _ := settings["env"].(map[string]any)
	if env == nil {
		t.Fatalf("no env block in %s", settingsPath)
	}
	return env
}

// The regression guard for the brick. writeClaudeProxyEnvForLocal is the code
// that chooses what token to hand Claude Code, and it used to hardcode the
// empty tenant key, so it wrote the dummy no matter what the daemon enforced.
// Claude Code has no fallback once the proxy env overrides its login.
func TestSetupWritesTheEnforcedTokenForLocalClaude(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef0123456789a"

	stateDir := settingsHome(t)
	home := os.Getenv("HOME")
	putFile(t, config.PathIn(stateDir), `{"token":"`+token+`"}`)

	written, err := writeClaudeProxyEnvForLocal()
	if err != nil {
		t.Fatalf("writeClaudeProxyEnvForLocal: %v", err)
	}
	if want := filepath.Join(home, ".claude", "settings.json"); written != want {
		t.Fatalf("wrote %s, want %s", written, want)
	}

	env := readClaudeEnv(t, written)
	got, _ := env["ANTHROPIC_AUTH_TOKEN"].(string)
	if got == "subrouter" {
		t.Fatal("setup wrote the dummy token while the daemon enforces a real one; this is the 401 that bricked every session")
	}
	if got != token {
		t.Fatalf("ANTHROPIC_AUTH_TOKEN = %q, want the enforced token %q", got, token)
	}
}

// Claude Code appends its own /v1. Recording the /v1 base URL that Codex stores
// would address every request to /v1/v1, so the two clients cannot share a
// value even though they share a daemon.
func TestLocalClaudeBaseURLOmitsTheVersionSegment(t *testing.T) {
	dir := t.TempDir()
	if err := writeClaudeProxyEnv(dir, codexProxyRootURL(localBaseURL()), "tok"); err != nil {
		t.Fatalf("writeClaudeProxyEnv: %v", err)
	}
	env := readClaudeEnv(t, filepath.Join(dir, "settings.json"))

	base, _ := env["ANTHROPIC_BASE_URL"].(string)
	if base == "" {
		t.Fatal("no ANTHROPIC_BASE_URL written")
	}
	if got := localBaseURL(); base == got {
		t.Errorf("ANTHROPIC_BASE_URL = %q, which is Codex's /v1 form; Claude appends its own", base)
	}
}

// When the daemon asks for no token, the dummy is correct: Claude Code requires
// the variable to be set.
func TestUnenforcedDaemonStillGetsTheDummyToken(t *testing.T) {
	settingsHome(t)
	written, err := writeClaudeProxyEnvForLocal()
	if err != nil {
		t.Fatal(err)
	}
	if got := readClaudeEnv(t, written)["ANTHROPIC_AUTH_TOKEN"]; got != "subrouter" {
		t.Errorf("ANTHROPIC_AUTH_TOKEN = %v, want the dummy when nothing is enforced", got)
	}
}

// Setup gives a new machine a token of its own, once. A machine that has a config.json without one keeps it so, and one whose
// settings stand in the places from before gets none, since the file would switch them off.
func TestSetupGivesANewMachineAToken(t *testing.T) {
	stateDir := settingsHome(t)
	if err := beginWithToken(); err != nil {
		t.Fatal(err)
	}
	first := clientToken()
	if err := beginWithToken(); err != nil || len(first) < 20 || clientToken() != first {
		t.Fatalf("the token is %d letters long, and other the second time: %v (%v)", len(first), clientToken() != first, err)
	}
	putFile(t, config.PathIn(stateDir), `{"turns_per_account":7}`)
	if err := beginWithToken(); err != nil || clientToken() != "" {
		t.Fatalf("a machine without a token got one (%v)", err)
	}
	for _, path := range config.Files(stateDir) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	putFile(t, filepath.Join(stateDir, "cloud.json"), `{"version":1,"localProxyToken":"own-token"}`)
	if err := beginWithToken(); err == nil || !strings.Contains(err.Error(), "cloud.json") || config.Exists(stateDir) {
		t.Fatalf("over the settings from before: %v", err)
	}
}

// A cloud.json that says only what a machine without one does closes the way back: the builds from before config.json do not start
// on one without a token in it. So none is begun, and one that is there keeps its token.
func TestNoCloudConfigIsBegunToSayNothing(t *testing.T) {
	commands := map[string][]string{"setup": {"setup", "--storage", "local", "--yes", "--no-config", "--no-background"}, "storage": {"storage", "local"}, "logout": {"logout"}}
	for name, args := range commands {
		t.Run(name, func(t *testing.T) {
			stateDir := settingsHome(t)
			path := os.Getenv("SUBROUTER_CLOUD_CONFIG")
			run := func() { // setup ends with an error, since no daemon is installed here
				_ = srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}.run(t.Context(), args)
			}
			run()
			if text, err := os.ReadFile(path); err == nil {
				t.Errorf("a cloud.json is begun: %s", text)
			}
			if name == "logout" { // where nobody is signed in it changes nothing at all
				return
			}
			putFile(t, path, `{"version":1,"localProxyToken":"own-token"}`)
			run()
			if stored, err := broker.LoadConfigRaw(path); err != nil || stored.LocalProxyToken != "own-token" || stored.CredentialSource != broker.CredentialSourceLocal {
				t.Errorf("one that was there says %q and has its token: %t (%v)", stored.CredentialSource, stored.LocalProxyToken == "own-token", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			putFile(t, config.PathIn(stateDir), `{"boxes":[{"name":"one","address":"https://203.0.113.5:31416","token":"srk_x"}]}`)
			run()
			if stored, err := broker.LoadConfigRaw(path); err != nil || stored.CredentialSource != broker.CredentialSourceLocal {
				t.Errorf("beside a box nobody had chosen, and now it says %q (%v)", stored.CredentialSource, err)
			}
		})
	}
}

// A Codex login says nothing about whether Claude Code can be served: the two
// draw from separate stores. Counting them as one pool is what let setup point
// Claude Code at a daemon holding no Claude credential.
func TestCodexAccountDoesNotUnblockClaudeClientConfig(t *testing.T) {
	in := basePlanInput()
	in.CredentialSource = broker.CredentialSourceLocal
	in.TeamModeReady = false
	in.LocalCodexAccounts = 1
	in.LocalClaudeAccounts = 0

	plan := buildSetupPlan(in)

	if !plan.selected(actionConfigCodex) {
		t.Error("Codex stayed blocked despite having a Codex account")
	}
	if plan.selected(actionConfigClaude) {
		t.Error("a Codex account unblocked Claude Code; that is the cross-provider bug")
	}
	item, ok := plan.find(actionConfigClaude)
	if !ok {
		t.Fatal("no Claude client item in the plan")
	}
	if item.Blocked == "" {
		t.Fatal("Claude item carries no blocked reason")
	}
	// The reason has to name the provider, or it sends someone to `sr add`
	// without saying which login is missing.
	if want := "Claude"; !strings.Contains(item.Blocked, want) {
		t.Errorf("blocked reason %q does not name %q", item.Blocked, want)
	}
}

// The mirror case: a Claude login must not unblock Codex.
func TestClaudeAccountDoesNotUnblockCodexClientConfig(t *testing.T) {
	in := basePlanInput()
	in.CredentialSource = broker.CredentialSourceLocal
	in.TeamModeReady = false
	in.LocalCodexAccounts = 0
	in.LocalClaudeAccounts = 1

	plan := buildSetupPlan(in)

	if plan.selected(actionConfigCodex) {
		t.Error("a Claude account unblocked Codex")
	}
	if !plan.selected(actionConfigClaude) {
		t.Error("Claude stayed blocked despite having a Claude account")
	}
}
