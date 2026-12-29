package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
// more (found 2026-12-29). Cleanup puts back what stood there, behind the link too.
func TestSetupWritesThroughALinkedConfig(t *testing.T) {
	home := sandboxHostConfig(t)
	reads := openClaudeReads
	openClaudeReads = 0
	t.Cleanup(func() { openClaudeReads = reads })
	was := map[string]string{} // by the link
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
		was[link] = before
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
	if err := takeClientsBack(func(string) bool { return true }, func(string) {}); err != nil {
		t.Fatal(err)
	}
	for link, before := range was {
		if target, err := os.Readlink(link); err != nil || filepath.Dir(target) != filepath.Join(home, "dotfiles") {
			t.Errorf("after a cleanup %s leads to %q: %v", link, target, err)
		}
		if after, err := os.ReadFile(link); err != nil || string(after) != before {
			t.Errorf("after a cleanup %s has %q, %v; want %q", link, after, err, before)
		}
	}
}
