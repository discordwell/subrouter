package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The observer feeds the item exactly the keys the writer would add, from the
// same predicate, so the item never names a key setup then leaves alone. The
// observed file is the user's own ~/.claude, so tool search is never among
// them, whatever the file says about it.
func TestClaudeToolSearchDetectorNamesTheMissingKeys(t *testing.T) {
	clearToolSearchEnv(t)
	home := sandboxHostConfig(t)
	dir := filepath.Join(home, ".claude")
	path := filepath.Join(dir, "settings.json")
	root := codexProxyRootURL(localBaseURL())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		extra string
		want  []string
	}{
		{extra: ``, want: []string{claudePromptCacheTTLEnv}},
		{extra: `,"CLAUDE_CODE_PROMPT_CACHE_TTL":"1h"`, want: nil},
		{extra: `,"ENABLE_TOOL_SEARCH":""`, want: []string{claudePromptCacheTTLEnv}},
		{extra: `,"CLAUDE_CODE_PROMPT_CACHE_TTL":"5m","ENABLE_TOOL_SEARCH":"false"`, want: nil},
	} {
		body := `{"env":{"ANTHROPIC_BASE_URL":"` + root + `","ANTHROPIC_AUTH_TOKEN":"subrouter"` + tc.extra + `}}`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		routed, missing := claudeRoutedSettingsForLocal(path, root)
		if !routed || !slices.Equal(missing, tc.want) {
			t.Fatalf("%s: routed=%v missing=%v, want routed and %v", body, routed, missing, tc.want)
		}
	}
}
