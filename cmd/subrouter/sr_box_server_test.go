package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The box in servers.json that the tests of the commands about a server use.

// seedLocalAPIKeyAccount stores one local account that needs no network, so a
// test can assert the local table renders without stubbing token refresh.
func seedLocalAPIKeyAccount(t *testing.T, store accounts.CodexStore) {
	t.Helper()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "apikey:workstation",
		AddedAt: "2026-08-18T00:00:00Z",
		Auth: accounts.CodexAuthFile{
			AuthMode:     "apikey",
			OpenAIAPIKey: "sk-test",
		},
	}); err != nil {
		t.Fatal(err)
	}
}

// addBoxServer registers a self-hosted server the way `sr remote add` does.
func addBoxServer(t *testing.T, store accounts.CodexStore, out *bytes.Buffer, boxURL string) {
	t.Helper()
	runner := srRunner{store: store, in: strings.NewReader(""), out: out, errOut: out}
	if err := runner.run(context.Background(), []string{
		"server", "add", "box",
		"--url", boxURL,
		"--admin-token", "box-token",
	}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
}

// startBoxUsageServer is a box answering usage-status on loopback. It is a real
// listener, not a RoundTripper stub: since the 2026-09 upstream merge every
// control request goes through upstream's transport policy, which pins a
// plaintext URL carrying an admin token to a loopback or verified-tailnet
// address and refuses a transport it cannot pin.
func startBoxUsageServer(t *testing.T) *httptest.Server {
	t.Helper()
	return startUsageServer(t, boxUsageStatuses())
}

// startUsageServer is startBoxUsageServer answering with statuses.
func startUsageServer(t *testing.T, statuses []remoteServerUsageStatus) *httptest.Server {
	t.Helper()
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/_subrouter/usage-status" {
			t.Errorf("path = %s, want /_subrouter/usage-status", req.URL.Path)
			http.NotFound(w, req)
			return
		}
		if got := req.Header.Get("Authorization"); got != "Bearer box-token" {
			t.Errorf("Authorization = %q, want the server admin token", got)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, _ := json.Marshal(statuses)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(box.Close)
	return box
}

// boxUsageStatuses is the box's usage-status body, whichever way it is read.
func boxUsageStatuses() []remoteServerUsageStatus {
	return []remoteServerUsageStatus{
		{
			ID:        "boxcodex@example.com",
			Email:     "boxcodex@example.com",
			Provider:  accounts.ProviderCodex,
			AuthMode:  accounts.AuthModeOAuth,
			AuthValid: true,
			PlanType:  "pro",
			Windows:   []accounts.UsageWindow{{Name: "primary", UsedPercent: 20, LimitWindowSeconds: int64((5 * time.Hour) / time.Second)}},
		},
		{
			ID:        "boxclaude",
			Provider:  accounts.ProviderClaude,
			AuthMode:  accounts.AuthModeOAuth,
			AuthValid: true,
			Windows:   []accounts.UsageWindow{{Name: "7d", UsedPercent: 30, ResetAfterSeconds: int64((2 * 24 * time.Hour) / time.Second)}},
		},
	}
}

func TestConfiguredRemoteServersSkipsBuiltIns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	unlockRemoteGateForTest(t)
	store := accounts.DefaultCodexStore()
	serverStore := defaultSRServerStore(store)
	if err := serverStore.update(func(file *srServerFile) error {
		file.Servers = []srServerConfig{
			{Name: "local", URL: "http://127.0.0.1:31415"},
			{Name: "cmux-local", URL: "http://127.0.0.1:31415"},
			{Name: "cmux", URL: "https://sr.cmux.com"},
			{Name: "blank", URL: "  "},
			{Name: "box", URL: "http://100.64.0.9:31415"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	servers, err := (srRunner{store: store}).configuredRemoteServers()
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 1 || servers[0].Name != "box" {
		t.Fatalf("configured remote servers = %+v, want only box", servers)
	}
}

// tailscaleOffline makes the transport policy see Tailscale switched off, the
// state that collapses a tailnet server to one red line. The policy runs the
// fake under a 2 s bound, so on a loaded machine the refusal can read "could
// not verify Tailscale" instead of "Tailscale is offline": assert on the red
// line, not on which of the two it is, and never compare two runs' output.
func tailscaleOffline(t *testing.T) {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "tailscale")
	script := "#!/bin/sh\nprintf '{\"Self\":{\"Online\":false}}\\n'\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tailscaleBinaryEnv, binary)
}

// addTailnetServer registers the box by a tailnet address, as servers.json
// holds it. Written directly: `server add` would try to reach the address.
func addTailnetServer(t *testing.T, store accounts.CodexStore) {
	t.Helper()
	if err := defaultSRServerStore(store).update(func(file *srServerFile) error {
		file.Servers = append(file.Servers, srServerConfig{
			Name:       "home",
			URL:        "http://100.64.0.9:31415",
			AdminToken: "box-token",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// peerStatusMachine is a scratch machine holding the remote key and one local
// account. Its state root is its own even when the shell exports
// SUBROUTER_STATE_DIR: these tests write servers.json.
func peerStatusMachine(t *testing.T) accounts.CodexStore {
	t.Helper()
	isolateGate(t)
	unlockRemoteGateForTest(t)
	t.Setenv("COLUMNS", "200")
	store := accounts.DefaultCodexStore()
	seedLocalAPIKeyAccount(t, store)
	return store
}

// signalingWriter closes seen once the output holds marker.
type signalingWriter struct {
	buf    bytes.Buffer
	marker string
	seen   chan struct{}
	once   sync.Once
}

func (w *signalingWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if strings.Contains(w.buf.String(), w.marker) {
		w.once.Do(func() { close(w.seen) })
	}
	return n, err
}

func withoutLockFiles(tree map[string]string) map[string]string {
	kept := map[string]string{}
	for path, value := range tree {
		if !strings.HasSuffix(path, ".lock") {
			kept[path] = value
		}
	}
	return kept
}
