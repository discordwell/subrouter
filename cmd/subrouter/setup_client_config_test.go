package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The plan offers to route Claude Code through Subrouter and separately reports
// whether that is already done. Those two have to agree. The detector looked for
// the /v1 base URL, which the writer never records, so the item stayed pending
// no matter how many times setup ran.
func TestClaudeConfigWriteAndDetectAgree(t *testing.T) {
	home := sandboxHostConfig(t)

	settingsPath := filepath.Join(home, ".claude", "settings.json")
	root := codexProxyRootURL(localBaseURL())
	if clientRoutesToLocal(settingsPath, root) {
		t.Fatal("an unwritten config was reported as already configured")
	}

	written, err := writeClaudeProxyEnvForLocal()
	if err != nil {
		t.Fatal(err)
	}
	if written != settingsPath {
		t.Fatalf("wrote %s, want %s", written, settingsPath)
	}
	if !clientRoutesToLocal(settingsPath, root) {
		body, _ := os.ReadFile(settingsPath)
		t.Fatalf("setup's own write is not detected as configured: %s", body)
	}
}

// Claude Code appends /v1 itself, so the stored value must be the bare root or
// every request goes to /v1/v1.
func TestClaudeBaseURLIsTheProxyRootNotTheV1Base(t *testing.T) {
	home := sandboxHostConfig(t)
	if _, err := writeClaudeProxyEnvForLocal(); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatal(err)
	}
	got := settings.Env["ANTHROPIC_BASE_URL"]
	if want := codexProxyRootURL(localBaseURL()); got != want {
		t.Errorf("ANTHROPIC_BASE_URL = %q, want %q", got, want)
	}
	if strings.HasSuffix(got, "/v1") {
		t.Error("stored the /v1 base URL; Claude Code would request /v1/v1")
	}
}

// CLAUDE_CONFIG_DIR relocates Claude Code's config dir, and Subrouter already
// exports it to every Claude child process -- so the writer must follow it too,
// while $HOME/.claude stays untouched.
func TestClaudeConfigHonorsClaudeConfigDir(t *testing.T) {
	home := sandboxHostConfig(t)
	configDir := filepath.Join(t.TempDir(), "claude-config")
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	written, err := writeClaudeProxyEnvForLocal()
	if want := filepath.Join(configDir, "settings.json"); err != nil || written != want {
		t.Fatalf("wrote %s (%v), want %s", written, err, want)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("$HOME/.claude was touched despite CLAUDE_CONFIG_DIR: %v", err)
	}
}

// A config file that is a link into a folder of dotfiles stays one, and the file
// behind it changes: setup put a file in its place, and the dotfiles applied no
// more (found 2026-12-29).
func TestSetupWritesThroughALinkedConfig(t *testing.T) {
	home := sandboxHostConfig(t)
	for name, write := range map[string]func() (string, error){
		".codex/config.toml":    writeCodexConfigForLocal,
		".claude/settings.json": writeClaudeProxyEnvForLocal,
	} {
		link, behind := filepath.Join(home, name), filepath.Join(home, "dotfiles", filepath.Base(name))
		before := map[string]string{"config.toml": "model = \"m\"\n", "settings.json": "{\"model\":\"m\"}\n"}[filepath.Base(name)]
		if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o700), os.MkdirAll(filepath.Dir(behind), 0o700),
			os.WriteFile(behind, []byte(before), 0o644), os.Symlink(behind, link)); err != nil {
			t.Fatal(err)
		}
		if _, err := write(); err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(behind)
		if target, linkErr := os.Readlink(link); err != nil || linkErr != nil || target != behind || !strings.Contains(string(after), "127.0.0.1") {
			t.Errorf("%s leads to %q (%v), and there is %q", name, target, linkErr, after)
		}
		if kept, err := os.ReadFile(link + ".bak"); err != nil || string(kept) != before {
			t.Errorf("%s.bak: %q, %v; want what was there", name, kept, err)
		}
	}
}

// The Codex side records the /v1 base URL, and its detector reads the same
// value, so a configured machine stops offering to configure it again.
func TestCodexConfigWriteAndDetectAgree(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)

	path := filepath.Join(codexHome, "config.toml")
	if clientRoutesToLocal(path, localBaseURL()) {
		t.Fatal("an unwritten config was reported as already configured")
	}
	written, err := writeCodexConfigForLocal()
	if err != nil {
		t.Fatal(err)
	}
	if written != path {
		t.Fatalf("wrote %s, want %s", written, path)
	}
	if !clientRoutesToLocal(path, localBaseURL()) {
		body, _ := os.ReadFile(path)
		t.Fatalf("setup's own write is not detected as configured: %s", body)
	}
}
