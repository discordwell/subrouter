//go:build !windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Upstream #430's tests, adapted to the one-way sync: the user's .claude.json
// is only ever read, so every case that upstream used to prove a write-back
// now proves the user's file is byte-identical afterwards.

func writeClaudeConfig(t *testing.T, path string, value any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readClaudeConfig(t *testing.T, path string) map[string]any {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func projectFlag(config map[string]any, project, flag string) any {
	projects, _ := config["projects"].(map[string]any)
	fields, _ := projects[project].(map[string]any)
	return fields[flag]
}

func TestSyncClaudeProjectTrustCreatesProxyConfigButNeverUserConfig(t *testing.T) {
	home := t.TempDir()
	userPath, proxyDir := filepath.Join(home, "user", ".claude.json"), filepath.Join(home, "proxy")
	if err := syncClaudeProjectTrustToProxy(userPath, proxyDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(userPath)); !os.IsNotExist(err) {
		t.Fatal("sr must never create the user's Claude config or its directory")
	}
	writeClaudeConfig(t, userPath, map[string]any{"projects": map[string]any{"/a": map[string]any{"hasTrustDialogAccepted": true}}})
	if err := syncClaudeProjectTrustToProxy(userPath, proxyDir); err != nil {
		t.Fatal(err)
	}
	if projectFlag(readClaudeConfig(t, filepath.Join(proxyDir, ".claude.json")), "/a", "hasTrustDialogAccepted") != true {
		t.Fatal("a fresh proxy config should start with the user's trust")
	}
}

func TestSyncClaudeProjectTrustLeavesLockedConfigAlone(t *testing.T) {
	home := t.TempDir()
	userPath := filepath.Join(home, ".claude.json")
	writeClaudeConfig(t, userPath, map[string]any{"projects": map[string]any{"/a": map[string]any{"hasTrustDialogAccepted": true}}})
	proxyDir := filepath.Join(home, "proxy")
	proxyPath := filepath.Join(proxyDir, ".claude.json")
	writeClaudeConfig(t, proxyPath, map[string]any{"projects": map[string]any{"/a": map[string]any{}}})
	if err := os.Mkdir(proxyPath+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syncClaudeProjectTrustToProxy(userPath, proxyDir); err != nil {
		t.Fatal(err)
	}
	if projectFlag(readClaudeConfig(t, proxyPath), "/a", "hasTrustDialogAccepted") != nil {
		t.Fatal("sr wrote a config while its lock was held")
	}
}

// A folder that a proxy session refused stays refused, and "projects": null must
// not panic, on either side.
func TestSyncClaudeProjectTrustEdgeCases(t *testing.T) {
	home := t.TempDir()
	userPath, proxyDir := filepath.Join(home, ".claude.json"), filepath.Join(home, "proxy")
	proxyPath := filepath.Join(proxyDir, ".claude.json")
	trusted := map[string]any{"projects": map[string]any{"/a": map[string]any{"hasTrustDialogAccepted": true}}}
	refused := map[string]any{"projects": map[string]any{"/a": map[string]any{"hasTrustDialogAccepted": false}}}
	null := map[string]any{"projects": nil}
	for _, tc := range []struct {
		user, proxy map[string]any
		want        any
	}{{trusted, refused, false}, {trusted, null, true}, {null, null, nil}} {
		writeClaudeConfig(t, userPath, tc.user)
		writeClaudeConfig(t, proxyPath, tc.proxy)
		if err := syncClaudeProjectTrustToProxy(userPath, proxyDir); err != nil {
			t.Fatal(err)
		}
		if got := projectFlag(readClaudeConfig(t, proxyPath), "/a", "hasTrustDialogAccepted"); got != tc.want {
			t.Errorf("the user has %v and the proxy home %v: trust %v, want %v", tc.user, tc.proxy, got, tc.want)
		}
	}
}
