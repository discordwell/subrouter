package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Claude Code treats ANTHROPIC_AUTH_TOKEN as an API-key client, and an API-key
// client asks for the 5-minute prompt cache on the main thread; a signed-in
// subscriber gets the 1-hour one. Measured 2026-09-24 through subrouter: 0
// one-hour cache tokens until CLAUDE_CODE_PROMPT_CACHE_TTL=1h was set. Every
// place subrouter writes or launches a Claude config therefore asks for 1h,
// unless the user already decided (PATCHES §21).

func readClaudeSettingsForTest(t *testing.T, path string) (map[string]any, map[string]any, []byte) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("parse %s: %v\n%s", path, err, body)
	}
	env, _ := doc["env"].(map[string]any)
	return doc, env, body
}

// withoutEnvForTest removes key from this process's environment for the rest
// of t. t.Setenv records the original first, so its cleanup puts it back (or
// unsets it again) when t ends.
func withoutEnvForTest(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}

// clearClaudeCacheTTLEnv takes both main-thread TTL variables, and CLAUDECODE,
// out of this process's environment. The writers and the detector read them (a
// TTL the user exported outside Claude Code is a decision), and the shell that
// runs these tests may export CLAUDE_CODE_PROMPT_CACHE_TTL itself or be a
// Claude Code tool subprocess (CLAUDECODE=1), so every test that expects the
// writer to add the key, or to leave it out, has to control them rather than
// inherit them.
func clearClaudeCacheTTLEnv(t *testing.T) {
	t.Helper()
	withoutEnvForTest(t, claudePromptCacheTTLEnv)
	withoutEnvForTest(t, claudeForcePromptCaching5mEnv)
	withoutEnvForTest(t, "CLAUDECODE")
	// The detector's "configured" also needs the tool-search decision, which an
	// export can supply as well.
	withoutEnvForTest(t, claudeToolSearchEnv)
}

// Env beats the promptCacheTtl setting inside Claude Code, so writing the env
// key over a user's setting would override them. Any recorded decision wins,
// including an empty value.
func TestClaudeCacheTTLWriterKeepsTheUsersDecision(t *testing.T) {
	cases := []struct {
		name     string
		seed     string
		wantKey  bool
		wantVal  string
		checkDoc func(t *testing.T, doc map[string]any)
	}{
		{name: "env 5m kept", seed: `{"env":{"CLAUDE_CODE_PROMPT_CACHE_TTL":"5m"}}`, wantKey: true, wantVal: "5m"},
		{name: "env empty kept", seed: `{"env":{"CLAUDE_CODE_PROMPT_CACHE_TTL":""}}`, wantKey: true, wantVal: ""},
		{name: "promptCacheTtl setting respected", seed: `{"promptCacheTtl":"5m"}`, wantKey: false,
			checkDoc: func(t *testing.T, doc map[string]any) {
				if doc["promptCacheTtl"] != "5m" {
					t.Errorf("promptCacheTtl = %v, want the user's 5m", doc["promptCacheTtl"])
				}
			}},
		{name: "FORCE_PROMPT_CACHING_5M respected", seed: `{"env":{"FORCE_PROMPT_CACHING_5M":"1"}}`, wantKey: false},
		{name: "subagent key is not a main-thread decision", seed: `{"env":{"CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL":"5m"}}`, wantKey: true, wantVal: "1h",
			checkDoc: func(t *testing.T, doc map[string]any) {
				env, _ := doc["env"].(map[string]any)
				if env["CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"] != "5m" {
					t.Errorf("subagent TTL = %v, want the user's 5m", env["CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"])
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearClaudeCacheTTLEnv(t)
			dir := t.TempDir()
			path := filepath.Join(dir, "settings.json")
			if err := os.WriteFile(path, []byte(tc.seed), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := writeClaudeProxyEnv(dir, "http://127.0.0.1:31415", "tok"); err != nil {
				t.Fatal(err)
			}
			doc, env, body := readClaudeSettingsForTest(t, path)
			got, ok := env[claudePromptCacheTTLEnv]
			if ok != tc.wantKey || (ok && got != tc.wantVal) {
				t.Fatalf("%s = %v (present %v), want present %v value %q:\n%s",
					claudePromptCacheTTLEnv, got, ok, tc.wantKey, tc.wantVal, body)
			}
			if env["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:31415" {
				t.Fatalf("routing was not written:\n%s", body)
			}
			if tc.checkDoc != nil {
				tc.checkDoc(t, doc)
			}
		})
	}
}

func countEnvKey(env []string, key string) (int, string) {
	n, last := 0, ""
	for _, kv := range env {
		if name, value, _ := strings.Cut(kv, "="); name == key {
			n++
			last = value
		}
	}
	return n, last
}

// claudeTTLEnvCase is one state that a writer or `sr setup` meets. Claude Code
// applies settings.json "env" over the environment a terminal launch starts
// with, so a TTL the user exported loses to any value a writer puts in
// settings.json, and an exported TTL is a decision the writers keep out of the
// way of. But only an export that is the user's:
//   - inside Claude Code (CLAUDECODE=1, set in every tool subprocess) the
//     environment is Claude Code's: it Object.assigns every settings source's
//     env into it, and `sr claude` injects 1h into the session it launches, so
//     a value there cannot be told apart from those and is not a decision;
//   - an exported CLAUDE_CODE_PROMPT_CACHE_TTL=1h is no conflict with the 1h the
//     writer writes, and settings.json is the only channel that reaches launches
//     that do not inherit the shell (the desktop app), so it is written anyway.
//
// FORCE_PROMPT_CACHING_5M exported outside Claude Code still counts, any value.
type claudeTTLEnvCase struct {
	name string
	env  [][2]string // applied with t.Setenv after all three are cleared
	file string      // the TTL in the file before setup writes it
	want any         // and after
}

func claudeTTLEnvCases() []claudeTTLEnvCase {
	inside := [2]string{"CLAUDECODE", "1"}
	return []claudeTTLEnvCase{
		{name: "nothing exported", want: "1h"},
		{name: "exported TTL 1h", env: [][2]string{{claudePromptCacheTTLEnv, "1h"}}, want: "1h"},
		{name: "exported TTL 5m", env: [][2]string{{claudePromptCacheTTLEnv, "5m"}}},
		{name: "exported TTL empty", env: [][2]string{{claudePromptCacheTTLEnv, ""}}},
		{name: "exported FORCE", env: [][2]string{{claudeForcePromptCaching5mEnv, "1"}}},
		{name: "inside Claude Code, TTL 5m", env: [][2]string{inside, {claudePromptCacheTTLEnv, "5m"}}, want: "1h"},
		{name: "inside Claude Code, FORCE", env: [][2]string{inside, {claudeForcePromptCaching5mEnv, "1"}}, want: "1h"},
		{name: "5m in the file", file: `,"CLAUDE_CODE_PROMPT_CACHE_TTL":"5m"`, want: "5m"},
	}
}

func applyClaudeTTLEnvCase(t *testing.T, tc claudeTTLEnvCase) {
	t.Helper()
	clearClaudeCacheTTLEnv(t)
	for _, kv := range tc.env {
		t.Setenv(kv[0], kv[1])
	}
}

// Setup writes the settings after each answer, so users from before the cache time get it with their next run, unless they decided.
// Subagents stay on 5m by design: a 1h write costs 2x base, 5m 1.25x.
func TestSetupWritesTheCacheTimeUnlessTheUserDecided(t *testing.T) {
	for _, tc := range claudeTTLEnvCases() {
		t.Run(tc.name, func(t *testing.T) {
			applyClaudeTTLEnvCase(t, tc)
			path := filepath.Join(sandboxHostConfig(t), ".claude", "settings.json")
			writeClaudeSettingsForTest(t, path, `{"env":{"ANTHROPIC_BASE_URL":"`+codexProxyRootURL(localBaseURL())+`","ANTHROPIC_AUTH_TOKEN":"subrouter"`+tc.file+`}}`)
			if _, err := writeClaudeProxyEnvForLocal(); err != nil {
				t.Fatal(err)
			}
			_, env, body := readClaudeSettingsForTest(t, path)
			if env[claudePromptCacheTTLEnv] != tc.want || env["CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"] != nil {
				t.Fatalf("setup's write: want the TTL %v, and none for subagents:\n%s", tc.want, body)
			}
		})
	}
}

// Where Claude Code goes is what env.ANTHROPIC_BASE_URL says, and not whether the local address stands somewhere in the file: setup
// takes no file for its own that sends the client elsewhere or that it cannot read, and writes over none.
func TestSetupReadsWhereClaudeCodeGoes(t *testing.T) {
	path := filepath.Join(sandboxHostConfig(t), ".claude", "settings.json")
	root := codexProxyRootURL(localBaseURL())
	rule := `{"permissions":{"allow":["Bash(curl -s ` + root + `/_subrouter/status)"]}`
	for text, want := range map[string]route{
		rule + `}`: itsOwnWay,
		rule + `,"env":{"ANTHROPIC_BASE_URL":"https://box.example.com:31415"}}`:          elsewhere,
		rule + `,"env":{"ANTHROPIC_BASE_URL":"http://localhost:` + urlPort(root) + `"}}`: throughUs,
		`{"env":{"ANTHROPIC_BASE_URL":"` + root + `"}} trailing garbage`:                 elsewhere,
	} {
		writeClaudeSettingsForTest(t, path, text)
		if got, why := claudeRoute(path); got != want {
			t.Errorf("%s: %v (%s), want %v", text, got, why, want)
		}
	}
	writeClaudeSettingsForTest(t, path, `{} trailing garbage`)
	if _, err := writeClaudeProxyEnvForLocal(); err == nil {
		t.Fatal("the writer rewrote an unparsable settings.json")
	}
}
