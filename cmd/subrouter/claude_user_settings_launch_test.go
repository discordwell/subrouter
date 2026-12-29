//go:build !windows

package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
)

// userClaudeSettingsFixture is a ~/.claude/settings.json shaped like the
// laptop's: hooks and permissions to carry, a credential helper and a forced
// login to drop, and an env that routes through the local daemon (the cutover)
// and selects Bedrock, none of which may reach a launch.
const userClaudeSettingsFixture = `{
	"hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "guard.sh"}]}]},
	"permissions": {"allow": ["Bash(ls:*)"]},
	"statusLine": {"type": "command", "command": "user-status"},
	"theme": "dark",
	"apiKeyHelper": "print-other-key",
	"forceLoginMethod": "console",
	"env": {
		"USER_ONLY": "kept",
		"ANTHROPIC_BASE_URL": "http://127.0.0.1:31415",
		"ANTHROPIC_AUTH_TOKEN": "the-daemon-token",
		"anthropic_custom_headers": "X-Other: 1",
		"CLAUDE_CODE_USE_BEDROCK": "1"
	}
}`

func writeUserClaudeSettings(t *testing.T, home string) {
	t.Helper()
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(userClaudeSettingsFixture), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readRecordedLaunchSettings(t *testing.T, path string) (map[string]any, map[string]any) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("parse launch settings: %v\n%s", err, body)
	}
	env, _ := doc["env"].(map[string]any)
	return doc, env
}

// assertUserSettingsCarried checks the private settings document: the user's
// hooks, permissions and status line are there, credential sources are not,
// and no user env entry displaced or duplicated a routing key.
func assertUserSettingsCarried(t *testing.T, doc, env map[string]any) {
	t.Helper()
	hooks, _ := doc["hooks"].(map[string]any)
	if _, ok := hooks["PreToolUse"]; !ok {
		t.Fatalf("the user's PreToolUse hook did not reach the launched Claude Code: %v", doc)
	}
	if doc["permissions"] == nil || doc["statusLine"] == nil {
		t.Fatalf("the user's permissions or status line did not reach the launched Claude Code: %v", doc)
	}
	for _, key := range []string{"apiKeyHelper", "forceLoginMethod"} {
		if _, ok := doc[key]; ok {
			t.Fatalf("credential-source setting %s leaked into the launch: %v", key, doc)
		}
	}
	if env["USER_ONLY"] != "kept" {
		t.Fatalf("the user's own env entry was dropped: %v", env)
	}
	for key := range env {
		if key == "anthropic_custom_headers" {
			t.Fatalf("a routing key in another letter case survived beside sr's: %v", env)
		}
	}
	if env["ANTHROPIC_AUTH_TOKEN"] == "the-daemon-token" || env["CLAUDE_CODE_USE_BEDROCK"] == "1" {
		t.Fatalf("the user's routing env reached the launch: %v", env)
	}
}

// Over the daemon's address and over its socket: a launch over the socket left
// the hooks out, so a guard hook did not run and nobody was told (found
// 2026-12-29). A choice made inside the profile goes before the person's own.
func TestClaudeLaunchesCarryTheUsersSettings(t *testing.T) {
	socket := servedClaudeSocket(t)
	for name, words := range map[string][]string{"address": nil, "socket": {"--unix-socket=" + socket}} {
		t.Run(name, func(t *testing.T) {
			clearClaudeCacheTTLEnv(t)
			writeUserClaudeSettings(t, sandboxHostConfig(t))
			recordDir := writeRecordingClaudeCLI(t)
			launchTargetEnv(t, healthServer(t, http.StatusOK).URL)
			store := claude.DefaultStore()
			if _, err := store.CreateProfile("work"); err != nil {
				t.Fatal(err)
			}
			profile := store.ClaudeConfigDir("work")
			if err := errors.Join(store.SetActiveProfile("work"),
				os.WriteFile(filepath.Join(profile, "settings.json"), []byte(`{"forceLoginMethod":"claudeai","theme":"light"}`), 0o600)); err != nil {
				t.Fatal(err)
			}
			runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
			if err := runner.claude(t.Context(), words); err != nil {
				t.Fatal(err)
			}
			doc, env := readRecordedLaunchSettings(t, filepath.Join(recordDir, "settings.json"))
			assertUserSettingsCarried(t, doc, env)
			if env["CLAUDE_CONFIG_DIR"] != profile || doc["theme"] != nil {
				t.Fatalf("folder %v, theme %v; want the profile's folder and its own theme", env["CLAUDE_CONFIG_DIR"], doc["theme"])
			}
		})
	}
}

func readRecordedArgs(t *testing.T, recordDir string) []string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(recordDir, "args"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(body)), "\n")
}

// writeRecordingClaudeCLIWithArgs is writeRecordingClaudeCLI that also records
// argv, and tolerates a launch with no --settings file.
func writeRecordingClaudeCLIWithArgs(t *testing.T) string {
	t.Helper()
	recordDir := writeRecordingClaudeCLI(t)
	script := `#!/bin/sh
printf '%s\n' "$@" > "$RECORD_DIR/args"
settings=
previous=
for arg in "$@"; do
  if [ "$previous" = "--settings" ]; then settings=$arg; fi
  previous=$arg
done
env > "$RECORD_DIR/env"
if [ -n "$settings" ]; then cp "$settings" "$RECORD_DIR/settings.json"; fi
`
	binDir := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return recordDir
}
