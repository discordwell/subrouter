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

// Env slices here are built by hand, never from os.Environ(): the shell that
// runs these tests may export CLAUDE_CODE_PROMPT_CACHE_TTL itself, and a test
// that inherits it passes without exercising the helper.
func TestClaudeCacheTTLLauncherHelper(t *testing.T) {
	base := []string{"PATH=/usr/bin", "HOME=/nonexistent"}
	cases := []struct {
		name     string
		env      []string
		settings map[string]any
		want     int
		wantVal  string
	}{
		{name: "adds exactly one", env: base, want: 1, wantVal: "1h"},
		{name: "inherited 5m kept", env: append(append([]string(nil), base...), "CLAUDE_CODE_PROMPT_CACHE_TTL=5m"), want: 1, wantVal: "5m"},
		{name: "inherited empty kept", env: append(append([]string(nil), base...), "CLAUDE_CODE_PROMPT_CACHE_TTL="), want: 1, wantVal: ""},
		{name: "FORCE env respected", env: append(append([]string(nil), base...), "FORCE_PROMPT_CACHING_5M=1"), want: 0},
		{name: "promptCacheTtl setting respected", env: base, settings: map[string]any{"promptCacheTtl": "5m"}, want: 0},
		{name: "settings env TTL respected", env: base, settings: map[string]any{"env": map[string]any{"CLAUDE_CODE_PROMPT_CACHE_TTL": "5m"}}, want: 0},
		{name: "settings env FORCE respected", env: base, settings: map[string]any{"env": map[string]any{"FORCE_PROMPT_CACHING_5M": "1"}}, want: 0},
		{name: "subagent key is not a main-thread decision", env: append(append([]string(nil), base...), "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL=5m"), want: 1, wantVal: "1h"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := append([]string(nil), tc.env...)
			got := withClaudeCacheTTL(in, tc.settings)
			n, val := countEnvKey(got, claudePromptCacheTTLEnv)
			if n != tc.want || (n > 0 && val != tc.wantVal) {
				t.Fatalf("%s appears %d time(s) with %q, want %d with %q:\n%s",
					claudePromptCacheTTLEnv, n, val, tc.want, tc.wantVal, strings.Join(got, "\n"))
			}
			if !strings.Contains(strings.Join(tc.env, "\n"), "SUBAGENT") {
				if n, _ := countEnvKey(got, "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"); n != 0 {
					t.Fatalf("the helper set the subagent TTL:\n%s", strings.Join(got, "\n"))
				}
			}
			// Applying it again must not add a second copy.
			if n2, _ := countEnvKey(withClaudeCacheTTL(got, tc.settings), claudePromptCacheTTLEnv); n2 != n {
				t.Fatalf("second application changed the count from %d to %d", n, n2)
			}
		})
	}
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

// The detector agrees with the writer in every state: a routed file without the
// key is configured exactly when the user has decided, and after setup's own
// write it is configured either way, so the `~` item is never offered forever
// and never hidden while the file lacks 1h. `sr setup` skips items marked "=":
// else users from before the TTL would never get it. Subagents stay on 5m by
// design: a 1h write costs 2x base, 5m 1.25x.
func TestClaudeCacheTTLDetectorCountsAnExportedDecision(t *testing.T) {
	for _, tc := range claudeTTLEnvCases() {
		t.Run(tc.name, func(t *testing.T) {
			applyClaudeTTLEnvCase(t, tc)
			path := filepath.Join(sandboxHostConfig(t), ".claude", "settings.json")
			root := codexProxyRootURL(localBaseURL())
			// Tool search is decided in the file, so configured turns on the
			// TTL alone.
			writeClaudeSettingsForTest(t, path, `{"env":{"ANTHROPIC_BASE_URL":"`+root+`","ANTHROPIC_AUTH_TOKEN":"subrouter","ENABLE_TOOL_SEARCH":"true"`+tc.file+`}}`)
			if routed, configured := claudeSettingsForLocal(path, root); !routed || configured != (tc.want != "1h") {
				t.Fatalf("before setup's write: routed=%v configured=%v", routed, configured)
			}
			if _, err := writeClaudeProxyEnvForLocal(); err != nil {
				t.Fatal(err)
			}
			_, env, body := readClaudeSettingsForTest(t, path)
			if env[claudePromptCacheTTLEnv] != tc.want || env["CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"] != nil {
				t.Fatalf("setup's write: want the TTL %v, and none for subagents:\n%s", tc.want, body)
			}
			if routed, configured := claudeSettingsForLocal(path, root); !routed || !configured {
				t.Fatalf("after setup's own write: routed=%v configured=%v, want both:\n%s", routed, configured, body)
			}
		})
	}
}

// "Routed" is what env.ANTHROPIC_BASE_URL says, not whether the local URL
// appears somewhere in the file: a permission rule naming the local status
// page routes nothing, and must not earn a `~` cache item.
func TestClaudeCacheTTLDetectorReadsTheBaseURLNotTheText(t *testing.T) {
	clearClaudeCacheTTLEnv(t)
	path := filepath.Join(sandboxHostConfig(t), ".claude", "settings.json")
	root := codexProxyRootURL(localBaseURL())
	for base, want := range map[string]bool{"https://box.example.com:31415": false, "http://localhost:" + urlPort(root): true} {
		writeClaudeSettingsForTest(t, path, `{"permissions":{"allow":["Bash(curl -s `+root+`/_subrouter/status)"]},"env":{"ANTHROPIC_BASE_URL":"`+base+`","ANTHROPIC_AUTH_TOKEN":"tok"}}`)
		routed, configured := claudeSettingsForLocal(path, root)
		if routed != want || configured {
			t.Fatalf("%s: routed=%v configured=%v, want routed=%v and not configured (no TTL)", base, routed, configured, want)
		}
		in := emptyPoolInput()
		in.LocalCodexAccounts, in.LocalClaudeAccounts = 1, 1
		in.ClaudeRouted, in.ClaudeConfigured = routed, configured
		if item, ok := buildSetupPlan(in).find(actionConfigClaude); !ok || (item.Change == "~") != want {
			t.Fatalf("%s: Change %q Summary %q: the cache-only item belongs to routed files only", base, item.Change, item.Summary)
		}
	}
}

// A file that routes but cannot be parsed keeps its old answer, "configured":
// the writer refuses to rewrite a file it cannot parse, so selecting the item
// would fail setup over a key it can never add.
func TestClaudeCacheTTLDetectorKeepsTheOldAnswerForAnUnparsableFile(t *testing.T) {
	clearClaudeCacheTTLEnv(t)
	path := filepath.Join(sandboxHostConfig(t), ".claude", "settings.json")
	root := codexProxyRootURL(localBaseURL())
	for base, want := range map[string]bool{root: true, "https://api.anthropic.com": false} {
		writeClaudeSettingsForTest(t, path, `{"env":{"ANTHROPIC_BASE_URL":"`+base+`"}} trailing garbage`)
		if routed, configured := claudeSettingsForLocal(path, root); routed != want || configured != want {
			t.Fatalf("%s: routed=%v configured=%v, want both %v", base, routed, configured, want)
		}
	}
	if _, err := writeClaudeProxyEnvForLocal(); err == nil {
		t.Fatal("the writer rewrote an unparsable settings.json")
	}
}
