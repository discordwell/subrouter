package main

import (
	"path/filepath"
	"testing"
)

// sandboxHostConfig fences a test off every host path the setup writers and
// probes resolve through the environment. Sandboxing HOME alone is not enough:
// defaultClaudeConfigDir prefers CLAUDE_CONFIG_DIR, and that variable is
// exported in exactly the shells these tests get run from — `sr claude env`
// prints `export CLAUDE_CONFIG_DIR=...` for users to eval, and every
// subrouter-wrapped Claude Code session carries it. A HOME-only sandbox let
// `go test ./cmd/subrouter` follow the ambient value and rewrite the user's
// real settings.json with a fixture token the live daemon rejects.
//
// Every test that reaches defaultClaudeConfigDir, defaultCodexConfigPath, or
// cloudModeConfig must call this (and may then override individual variables
// with its own temp paths, as TestClaudeConfigHonorsClaudeConfigDir does).
func sandboxHostConfig(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Empty means "not set" to defaultClaudeConfigDir, so the writer falls
	// back to $HOME/.claude inside the sandbox.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(home, "state"))
	// A missing cloud.json loads as the default config, so pointing at a
	// not-yet-written path inside HOME is safe and keeps the real
	// ~/.config/subrouter/cloud.json (live tokens) out of reach.
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(home, "cloud.json"))
	return home
}
