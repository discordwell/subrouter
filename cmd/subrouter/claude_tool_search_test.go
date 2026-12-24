package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Claude Code turns tool search off whenever ANTHROPIC_BASE_URL names a
// non-Anthropic host, and says so: "[ToolSearch:optimistic] disabled:
// ANTHROPIC_BASE_URL=... is not a first-party Anthropic host. Set
// ENABLE_TOOL_SEARCH=true ... if your proxy forwards tool_reference blocks"
// (2.1.283). Every Claude Code session routed through Subrouter therefore ran
// without deferred tools, loading every MCP schema up front (upstream #463).
// These drive the real writer, launcher and setup detector.
//
// The key is spelled out rather than taken from the production constant so the
// file compiles against the tree before the port, where each test fails on the
// missing key rather than on a missing symbol.
const toolSearchKeyForTest = "ENABLE_TOOL_SEARCH"

// clearToolSearchEnv takes ENABLE_TOOL_SEARCH, the TTL keys and CLAUDECODE out
// of this process's environment: the writer and detector read an export, and
// the shell running the tests may be a Claude Code session exporting any of
// them.
func clearToolSearchEnv(t *testing.T) {
	t.Helper()
	clearClaudeCacheTTLEnv(t)
	withoutEnvForTest(t, toolSearchKeyForTest)
}

func TestClaudeToolSearchReachesTheLaunchedClaude(t *testing.T) {
	clearToolSearchEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	recordDir := writeRecordingClaudeCLI(t)

	env, overlay := launchRecordedProxyClaude(t, recordDir, t.TempDir())
	if overlay["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:31415" {
		t.Fatalf("calibration: the launch was not routed through the proxy: %v", overlay)
	}
	if n, val := countEnvKey(env, toolSearchKeyForTest); n != 1 || val != "true" {
		t.Fatalf("routed Claude Code saw %s %d time(s) with %q, want once with \"true\"; without it Claude Code turns tool search off behind a non-Anthropic base URL:\n%s",
			toolSearchKeyForTest, n, val, strings.Join(env, "\n"))
	}
	// In the private --settings file the value would outrank the user's and the
	// profile's settings.json, where a user's own "false" has to win.
	if _, ok := overlay[toolSearchKeyForTest]; ok {
		t.Fatalf("the private --settings file carries %s, which outranks the user's settings.json: %v",
			toolSearchKeyForTest, overlay)
	}

	for _, value := range []string{"false", "auto:5", ""} {
		t.Setenv(toolSearchKeyForTest, value)
		env, _ = launchRecordedProxyClaude(t, recordDir, t.TempDir())
		if n, val := countEnvKey(env, toolSearchKeyForTest); n != 1 || val != value {
			t.Fatalf("the user's own %s=%q became %d entries, last %q:\n%s",
				toolSearchKeyForTest, value, n, val, strings.Join(env, "\n"))
		}
	}
}

// In a Subrouter profile directory (profileOwned) the writer asks for tool
// search, and a value already in the file is the user's decision. The profile's
// settings.json is what a launch pointed at the profile reads.
func TestClaudeToolSearchWriterAsksForTrueUnlessTheUserChose(t *testing.T) {
	clearToolSearchEnv(t)
	for seed, want := range map[string]string{`{}`: "true", `{"env":{"ENABLE_TOOL_SEARCH":"false"}}`: "false"} {
		path := filepath.Join(t.TempDir(), "claude", "settings.json")
		writeClaudeSettingsForTest(t, path, seed)
		if err := writeClaudeProxyEnvCanonical(filepath.Dir(path), "http://127.0.0.1:31415", "tok", true); err != nil {
			t.Fatal(err)
		}
		if _, env, body := readClaudeSettingsForTest(t, path); env[toolSearchKeyForTest] != want {
			t.Fatalf("%s was written as, want %s:\n%s", seed, want, body)
		}
	}
}

// An export is the user's decision only outside Claude Code: settings.json env
// beats a shell export for a terminal launch, so writing "true" over "false"
// would override them.
func TestClaudeToolSearchWriterRespectsAnExportedDecision(t *testing.T) {
	for insideClaudeCode, want := range map[string]any{"": nil, "1": "true"} {
		clearToolSearchEnv(t)
		t.Setenv(toolSearchKeyForTest, "false")
		t.Setenv("CLAUDECODE", insideClaudeCode)
		dir := filepath.Join(t.TempDir(), "claude")
		if err := writeClaudeProxyEnvCanonical(dir, "http://127.0.0.1:31415", "tok", true); err != nil {
			t.Fatal(err)
		}
		if _, env, body := readClaudeSettingsForTest(t, filepath.Join(dir, "settings.json")); env[toolSearchKeyForTest] != want {
			t.Fatalf("exported false with CLAUDECODE=%q: want %v in\n%s", insideClaudeCode, want, body)
		}
	}
}

// The user's own config dir (defaultClaudeConfigDir) is what a plain `claude`
// reads, and client-config writers there are a known brick class, so until the
// owner signs off on the routed-session canary no cutover writer puts
// ENABLE_TOOL_SEARCH there and setup does not report its absence as pending
// (claudeRoutedToolSearch). Only the `sr claude` launch environment
// (withClaudeToolSearch, above) and Subrouter profile directories carry it.
func TestClaudeToolSearchStaysOutOfTheUserClaudeConfig(t *testing.T) {
	clearToolSearchEnv(t)
	path := filepath.Join(sandboxHostConfig(t), ".claude", "settings.json")
	root := codexProxyRootURL(localBaseURL())
	if _, err := writeClaudeProxyEnvForLocal(); err != nil {
		t.Fatal(err)
	}
	_, env, body := readClaudeSettingsForTest(t, path)
	if env["ANTHROPIC_BASE_URL"] != root || env["CLAUDE_CODE_PROMPT_CACHE_TTL"] != "1h" {
		t.Fatalf("setup did not route or ask for the TTL:\n%s", body)
	}
	if _, ok := env[toolSearchKeyForTest]; ok {
		t.Fatalf("setup put %s into the settings.json plain `claude` reads:\n%s", toolSearchKeyForTest, body)
	}
	if routed, missing := claudeRoutedSettingsForLocal(path, root); !routed || len(missing) != 0 {
		t.Fatalf("routed=%v missing=%v, want nothing missing: setup would re-open every finished cutover", routed, missing)
	}
}
