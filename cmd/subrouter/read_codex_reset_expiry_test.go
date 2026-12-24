package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/internal/proxy"
	"github.com/discordwell/subrouter/internal/storepath"
)

// The daemon as serve starts it reads a Codex account's credit list by itself
// (PATCHES §91.1), with no client request. serve runs in a child of the test
// binary over one stored Codex account whose usage reading, persisted by a
// sweep as serve's own sweep persists it, holds a credit. The child can reach
// nothing but loopback, so the read fails, and the reader's failure line is
// the proof that it ran.
func TestServeReadsACodexCreditListByItself(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sandboxHostConfig(t)
	const email = "credits@example.com"
	if err := accounts.DefaultCodexStore().SaveStored(accounts.StoredCodexAccount{
		Email:                 email,
		OAuthCredentialOrigin: accounts.CodexOAuthOriginIsolatedServerLogin,
		AddedAt:               time.Now().UTC().Format(time.RFC3339),
		Auth:                  codexAuthValidFor(email, "acct_credits", 30*24*time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	codexStore := accounts.DefaultCodexStoreForReadOnlyInspection()
	codexStore.DisableActiveAuthSync = true
	codexStore.RequireIsolatedOAuth = true
	usage := &http.Client{Transport: srRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"plan_type":"pro","rate_limit":{"limit_reached":false,"secondary_window":{"used_percent":40,"limit_window_seconds":604800,"reset_after_seconds":300000}},` +
			`"rate_limit_reset_credits":{"available_count":1}}`
		status := http.StatusOK
		if req.URL.Path != "/backend-api/wham/usage" {
			t.Errorf("the sweep sent %s %s; only the usage read is answered", req.Method, req.URL.Path)
			status, body = http.StatusNotFound, `{}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	ref, err := proxy.OpenAccountRefWithSources(context.Background(), codexStore, agentclaude.DefaultStoreForReadOnlyInspection(), usage, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows := ref.UsageStatuses(context.Background())
	if len(rows) != 1 || rows[0].ComplimentaryReset == nil || rows[0].ComplimentaryReset.Remaining == nil || *rows[0].ComplimentaryReset.Remaining != 1 {
		t.Fatalf("calibration: the sweep's rows %+v, want the one account holding one credit", rows)
	}

	putFile(t, config.PathIn(storepath.StateDir()), `{"listen":"127.0.0.1:0"}`)
	args, err := json.Marshal([]string{
		// No sweep and no score fetch: the persisted reading is the only one.
		"--fetch-usage=false",
		"--sr-switch-interval=0",
	})
	if err != nil {
		t.Fatal(err)
	}
	var output lockedBuffer
	child := exec.Command(binary, "-test.run=^$")
	child.Env = append(os.Environ(),
		"SUBROUTER_TEST_SERVE_CHILD="+string(args),
		// Every address but loopback goes to a closed port.
		"HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=",
	)
	child.Stdout, child.Stderr = &output, &output
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})

	const readFailed = "codex reset credit list read failed; the last good expiry dates stand"
	deadline := time.Now().Add(90 * time.Second)
	for !strings.Contains(output.String(), readFailed) {
		if time.Now().After(deadline) {
			t.Fatalf("serve never read the credit list within 90s; its output:\n%s", output.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, line := range strings.Split(output.String(), "\n") {
		if strings.Contains(line, readFailed) && (!strings.Contains(line, email) || !strings.Contains(line, "127.0.0.1:1")) {
			t.Fatalf("the failure line %q does not name the account and the closed proxy", line)
		}
	}
}
