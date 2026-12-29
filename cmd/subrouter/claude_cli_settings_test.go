//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
)

const cliSettingsHookCommand = "echo cli-pretooluse-hook"

// cliSettingsHookBody is a caller's --settings value: a PreToolUse hook plus
// a routing override that sr must not let through.
const cliSettingsHookBody = `{
	"hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "` + cliSettingsHookCommand + `"}]}]},
	"env": {"ANTHROPIC_BASE_URL": "http://cli-settings.invalid", "CLI_SETTINGS_ONLY": "kept"}
}`

// installSettingsCapturingClaude puts a fake claude first on PATH that
// copies whatever --settings file it is launched with to capturePath.
func installSettingsCapturingClaude(t *testing.T, home string) (capturePath, argsPath string) {
	t.Helper()
	binDir := filepath.Join(home, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	capturePath = filepath.Join(home, "launched-settings.json")
	argsPath = filepath.Join(home, "launched-args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(argsPath) + "\nprev=''\nfor arg in \"$@\"; do\n  if [ \"$prev\" = '--settings' ]; then settings=$arg; break; fi\n  prev=$arg\ndone\ncat \"$settings\" > " + shellQuote(capturePath) + "\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return capturePath, argsPath
}

type launchedClaudeSettings struct {
	Env   map[string]string `json:"env"`
	Hooks map[string][]struct {
		Matcher string `json:"matcher"`
		Hooks   []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"hooks"`
	} `json:"hooks"`
}

func readLaunchedClaudeSettings(t *testing.T, capturePath, argsPath string) launchedClaudeSettings {
	t.Helper()
	argsBody, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(argsBody), "--settings\n") != 1 {
		t.Fatalf("Claude must get exactly one --settings argument, got:\n%s", argsBody)
	}
	body, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatal(err)
	}
	var settings launchedClaudeSettings
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatalf("launched settings = %q: %v", body, err)
	}
	return settings
}

func requireCLIPreToolUseHook(t *testing.T, settings launchedClaudeSettings) {
	t.Helper()
	for _, group := range settings.Hooks["PreToolUse"] {
		for _, hook := range group.Hooks {
			if group.Matcher == "Bash" && hook.Type == "command" && hook.Command == cliSettingsHookCommand {
				return
			}
		}
	}
	t.Fatalf("the --settings PreToolUse hook did not reach the launched claude: %+v", settings.Hooks)
}

// Each launcher hands on the caller's --settings, its hooks and env and not its
// route. managedClaudeLaunchArgs drops the flag from argv on every one, and a
// healthy socket used to lose them (PATCHES §30).
func TestEveryClaudeLaunchKeepsCLISettings(t *testing.T) {
	inline := []string{"--settings", cliSettingsHookBody, "-p", "hi"}
	path := filepath.Join(t.TempDir(), "cli-settings.json")
	if err := os.WriteFile(path, []byte(cliSettingsHookBody), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := srRunner{in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	pooled := func(home string, args []string) error {
		return runner.launchProxyClaude(t.Context(), args, "http://127.0.0.1:31415", "subrouter", filepath.Join(home, "proxy"), "")
	}
	socket := filepath.Join(t.TempDir(), "claude.sock")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	managed := "http://" + listener.Addr().String()
	for name, tc := range map[string]struct {
		args       []string
		launch     func(home string, args []string) error
		key, route string
	}{
		"pooled, a file":      {[]string{"--settings", path, "-p", "hi"}, pooled, "ANTHROPIC_BASE_URL", "http://127.0.0.1:31415"},
		"pooled, file equals": {[]string{"--settings=" + path, "-p", "hi"}, pooled, "ANTHROPIC_BASE_URL", "http://127.0.0.1:31415"},
		"socket": {inline, func(home string, args []string) error {
			return runner.launchSocketClaude(t.Context(), args, socket, filepath.Join(home, "proxy"))
		}, "ANTHROPIC_UNIX_SOCKET", socket},
		"managed": {inline, func(home string, args []string) error {
			store := claude.Store{Dir: filepath.Join(home, ".subrouter", "codex")}
			if _, err := store.CreateProfile("work"); err != nil {
				return err
			}
			routed := `{"env":{"ANTHROPIC_BASE_URL":"` + strings.Replace(managed, "127.0.0.1", "localhost", 1) + `","ANTHROPIC_AUTH_TOKEN":"secret"}}`
			if err := os.WriteFile(filepath.Join(store.ClaudeConfigDir("work"), "settings.json"), []byte(routed), 0o600); err != nil {
				return err
			}
			loggedIn := func(context.Context, string, string) (*claude.AuthStatus, error) {
				return &claude.AuthStatus{LoggedIn: true}, nil
			}
			return claudeRunner{store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard, authStatus: loggedIn}.runClaude(t.Context(), "work", args)
		}, "ANTHROPIC_BASE_URL", managed},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("TMPDIR", home)
			capturePath, argsPath := installSettingsCapturingClaude(t, home)
			if err := tc.launch(home, tc.args); err != nil {
				t.Fatal(err)
			}
			settings := readLaunchedClaudeSettings(t, capturePath, argsPath)
			requireCLIPreToolUseHook(t, settings)
			if settings.Env["CLI_SETTINGS_ONLY"] != "kept" || settings.Env[tc.key] != tc.route || settings.Env["ANTHROPIC_BASE_URL"] == "http://cli-settings.invalid" {
				t.Fatalf("launched with %v, want the caller's env and %s=%s", settings.Env, tc.key, tc.route)
			}
		})
	}
}

// A bad --settings value ends a pooled launch before anybody is asked for
// anything.
func TestPooledClaudeRejectsBadSettingsBeforeItAsks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(home, "cloud.json"))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusTeapot)
	}))
	defer server.Close()
	store := accounts.CodexStore{Dir: filepath.Join(home, "store", "accounts")}
	boxesHere(t, config.Box{Name: "team", Address: server.URL, AdminToken: "box-token"})
	t.Setenv("SUBROUTER_CODEX_SERVER", "team")
	runner := srRunner{store: store, client: server.Client(), in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	for name, args := range map[string][]string{
		"missing file": {"--settings", filepath.Join(home, "missing.json"), "-p", "hi"},
		"bad json":     {"--settings", "{not json", "-p", "hi"},
		"no value":     {"-p", "hi", "--settings"},
	} {
		t.Run(name, func(t *testing.T) {
			err := runner.proxyClaudeSelectedRemote(t.Context(), args, claudeProxyLaunchOptions{})
			if err == nil || !strings.Contains(err.Error(), "--settings") {
				t.Fatalf("launch error = %v, want a --settings error", err)
			}
		})
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("bad --settings still sent %d server request(s)", got)
	}
}
