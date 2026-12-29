//go:build !windows

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/claude"
)

// A session on the pool, by this machine's daemon or a server's, runs in a home of its own, and has the person's skills, agents,
// CLAUDE.md, history and the folders that they trust: without them it began without skills, and asked about each trusted folder again
// (upstream #430, #441). It does not get their settings.json, whose apiKeyHelper would lead it past the pool, nor what they allowed in
// a folder. And nothing that plain claude reads is written: not ~/.claude.json, and no login comes there.
func TestClaudeProxyHomeSharesTheUsersSkillsAndMemory(t *testing.T) {
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"ok":true}`) }))
	defer pool.Close()
	hosted := srServerConfig{URL: pool.URL, TenantKey: testTenantKey}
	for name, scope := range map[string]string{"this machine's": "local", "a server's": claudeProxyScope(hosted)} {
		t.Run(name, func(t *testing.T) {
			home := sandboxHostConfig(t)
			if t.Setenv("SUBROUTER_LOCAL_BASE_URL", pool.URL+"/v1"); scope != "local" {
				launchOnHosted(t, pool.URL)
			}
			requireSharedHome(t, home, scope)
		})
	}
}

func requireSharedHome(t *testing.T, home, scope string) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	theirs, storeDir := filepath.Join(home, ".claude"), claude.DefaultStore().Dir
	pooled := claudeProxyConfigDir(storeDir, scope, "")
	files := map[string]string{
		filepath.Join(home, ".claude.json"):               `{"projects":{"/work/trusted":{"hasTrustDialogAccepted":true,"allowedTools":["Bash"]},"/work/untrusted":{"hasTrustDialogAccepted":false}}}`,
		filepath.Join(theirs, "skills/ci-wait/SKILL.md"):  "a skill\n",
		filepath.Join(theirs, "agents/one.md"):            "an agent\n",
		filepath.Join(theirs, "hooks/guard.sh"):           "a hook\n",
		filepath.Join(theirs, "output-styles/brief.md"):   "a style\n",
		filepath.Join(theirs, "projects/work/chat.jsonl"): "{}\n",
		filepath.Join(theirs, "CLAUDE.md"):                "user memory\n",
		filepath.Join(theirs, "settings.json"):            `{"apiKeyHelper":"leak"}`,
		filepath.Join(pooled, ".credentials.json"):        "proxy-secret",
		filepath.Join(pooled, ".claude.json"):             `{"userID":"proxy-user","projects":{"/work/proxy-only":{"hasTrustDialogAccepted":true,"history":["x"]}}}`,
	}
	for path, body := range files {
		putFile(t, path, body)
	}
	runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	if err := runner.claude(t.Context(), []string{"proxy"}); err != nil {
		t.Fatal(err)
	}
	for path, body := range files {
		if now, err := os.ReadFile(path); err != nil || string(now) != body && path != filepath.Join(pooled, ".claude.json") {
			t.Errorf("%s was written: %q, %v", path, now, err)
		}
	}
	for _, shared := range []string{"skills/ci-wait/SKILL.md", "agents/one.md", "hooks/guard.sh", "output-styles/brief.md", "projects/work/chat.jsonl", "CLAUDE.md"} {
		if body, err := os.ReadFile(filepath.Join(pooled, shared)); err != nil || string(body) != files[filepath.Join(theirs, shared)] {
			t.Errorf("a session on the pool reads %q of the person's %s, %v", body, shared, err)
		}
	}
	for _, not := range []string{filepath.Join(pooled, "settings.json"), filepath.Join(pooled, "commands"), filepath.Join(theirs, ".credentials.json"), filepath.Join(home, ".claude.json.lock")} {
		if _, err := os.Lstat(not); !os.IsNotExist(err) {
			t.Errorf("there is a %s now: %v", not, err)
		}
	}
	state, _ := os.ReadFile(filepath.Join(pooled, ".claude.json"))
	for text, want := range map[string]bool{`"/work/trusted"`: true, `"/work/proxy-only"`: true, `"history"`: true, `"proxy-user"`: true, "/work/untrusted": false, "allowedTools": false} {
		if strings.Contains(string(state), text) != want || strings.Count(string(state), `"hasTrustDialogAccepted": true`)+strings.Count(string(state), `"hasTrustDialogAccepted":true`) != 2 {
			t.Errorf("%s in what Claude Code knows of folders: want %v\n%s", text, want, state)
		}
	}

	// A store of a test never touches the person's home.
	elsewhere := t.TempDir()
	if err := prepareClaudeProxySharedState(elsewhere, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Errorf("another store's home got %d entries", len(entries))
	}
}
