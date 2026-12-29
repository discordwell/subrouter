package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The 2026-09 upstream merge moved `sr claude`'s routing values out of the
// child environment into a private --settings file (launchProxyClaude), so the
// 1-hour prompt cache (PATCHES §21) rides on the credential-free child
// environment instead. These pin that composition end to end: the launched
// Claude Code sees the TTL in its environment, never the proxy token there,
// and the private settings file carries no TTL that would outrank the user's
// own settings.json.

func writeRecordingClaudeCLI(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the recording Claude CLI is a POSIX shell script")
	}
	binDir := filepath.Join(t.TempDir(), "bin")
	recordDir := filepath.Join(t.TempDir(), "records")
	for _, dir := range []string{binDir, recordDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
settings=
previous=
for arg in "$@"; do
  if [ "$previous" = "--settings" ]; then settings=$arg; fi
  previous=$arg
done
env > "$RECORD_DIR/env"
cp "$settings" "$RECORD_DIR/settings.json"
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RECORD_DIR", recordDir)
	return recordDir
}

func launchRecordedProxyClaude(t *testing.T, recordDir, configDir string) (env []string, overlay map[string]string) {
	t.Helper()
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	if err := runner.runProxyClaude(t.Context(), nil, "http://127.0.0.1:31415/v1", "tok", configDir); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(recordDir, "env"))
	if err != nil {
		t.Fatal(err)
	}
	settingsBody, err := os.ReadFile(filepath.Join(recordDir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(settingsBody, &doc); err != nil {
		t.Fatalf("parse private settings: %v\n%s", err, settingsBody)
	}
	return strings.Split(strings.TrimSpace(string(body)), "\n"), doc.Env
}

// A pooled chat asks for the 1-hour cache, in the environment, which loses to
// any settings file, and not at all where the person has decided: in the shell,
// or in the settings.json that this Claude Code reads. Without a profile that is
// ~/.claude, whatever CLAUDE_CONFIG_DIR says here. The proxy token is not there.
func TestClaudeCacheTTLReachesTheLaunchedClaude(t *testing.T) {
	const decided = `{"promptCacheTtl":"5m"}`
	for name, tc := range map[string]struct {
		profile, elsewhere, home string    // each folder's settings.json; without the first there is no profile
		shell                    [2]string // a variable
		want                     []string
	}{
		"a profile that says nothing":                  {profile: `{}`, want: []string{claudeRoutedPromptCacheTTL}},
		"a profile that has decided":                   {profile: decided},
		"no profile":                                   {elsewhere: decided, want: []string{claudeRoutedPromptCacheTTL}},
		"no profile, and ~/.claude has decided":        {home: `{"env":{"FORCE_PROMPT_CACHING_5M":"1"}}`},
		"no profile, and ~/.claude has the variable":   {home: `{"env":{"CLAUDE_CODE_PROMPT_CACHE_TTL":"5m"}}`},
		"a profile, and ~/.claude has decided":         {profile: `{}`, home: decided},
		"the shell has decided":                        {profile: `{}`, shell: [2]string{claudePromptCacheTTLEnv, "5m"}, want: []string{"5m"}},
		"the shell has it empty":                       {profile: `{}`, shell: [2]string{claudePromptCacheTTLEnv, ""}, want: []string{""}},
		"the shell forces five minutes":                {profile: `{}`, shell: [2]string{claudeForcePromptCaching5mEnv, "1"}},
		"the shell has decided for subagents, no more": {profile: `{}`, shell: [2]string{"CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL", "5m"}, want: []string{claudeRoutedPromptCacheTTL}},
	} {
		t.Run(name, func(t *testing.T) {
			clearClaudeCacheTTLEnv(t)
			home, elsewhere, profile := sandboxHostConfig(t), t.TempDir(), ""
			t.Setenv("CLAUDE_CONFIG_DIR", elsewhere)
			if tc.profile != "" {
				profile = t.TempDir()
			}
			for folder, settings := range map[string]string{profile: tc.profile, elsewhere: tc.elsewhere, filepath.Join(home, ".claude"): tc.home} {
				if settings != "" {
					if err := errors.Join(os.MkdirAll(folder, 0o700), os.WriteFile(filepath.Join(folder, "settings.json"), []byte(settings), 0o600)); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.shell[0] != "" {
				t.Setenv(tc.shell[0], tc.shell[1])
			}
			env, overlay := launchRecordedProxyClaude(t, writeRecordingClaudeCLI(t), profile)
			var got []string
			for _, item := range env {
				if value, ok := strings.CutPrefix(item, claudePromptCacheTTLEnv+"="); ok {
					got = append(got, value)
				}
			}
			if _, outranks := overlay[claudePromptCacheTTLEnv]; outranks || !slices.Equal(got, tc.want) {
				t.Errorf("the environment has %q, --settings has it: %v; want %q and no", got, outranks, tc.want)
			}
			if n, _ := countEnvKey(env, "ANTHROPIC_AUTH_TOKEN"); n != 0 || overlay["ANTHROPIC_AUTH_TOKEN"] != "tok" {
				t.Errorf("the proxy token is in the environment %d times, and %q in --settings", n, overlay["ANTHROPIC_AUTH_TOKEN"])
			}
		})
	}
}
