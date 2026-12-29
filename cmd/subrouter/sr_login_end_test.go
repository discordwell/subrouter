package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/proxy"
)

func TestStatusSaysALoginIsAboutToEnd(t *testing.T) {
	now := time.Now()
	row := func(id string, days int, message string) proxy.AccountUsageStatus {
		status := proxy.AccountUsageStatus{AccountStatus: proxy.AccountStatus{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, AuthChecked: true, AuthValid: message == "", Error: message}}
		if days != 0 {
			status.LoginEndsAt = now.Add(time.Duration(days) * 24 * time.Hour)
		}
		return status
	}
	var out bytes.Buffer
	displayUsageRows(&out, "sr", usageRowsFromServerUsageStatuses([]proxy.AccountUsageStatus{
		row("soon", 6, ""), row("later", 20, ""), row("unknown", 0, ""),
		row("ended", 1, "Claude OAuth refresh failed: 400 Bad Request: invalid_grant"),
	}), false)
	text := out.String()
	day := func(days int) string { return now.Add(time.Duration(days) * 24 * time.Hour).UTC().Format("2006-01-02") }
	want := "soon [claude]: login ends between " + day(3) + " and " + day(6) + " (re-auth with: sr claude addr soon)"
	if !strings.Contains(text, want) {
		t.Errorf("no line %q in:\n%s", want, text)
	}
	if got := strings.Count(text, "login ends"); got != 1 {
		t.Errorf("%d login-end lines, want only the account that ends soon:\n%s", got, text)
	}
}

// A server from before the field refuses the whole import over it. The browser
// sign-in is spent by then, so the login goes up without its date.
func TestAnOlderServerStillGetsTheLogin(t *testing.T) {
	for _, older := range []bool{false, true} {
		var installed map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodPost {
				body, _ := io.ReadAll(req.Body)
				if older && bytes.Contains(body, []byte("refreshTokenExpiresAt")) {
					http.Error(w, `invalid account import body: unknown field "refreshTokenExpiresAt" (client and server versions differ; update the older side)`, http.StatusBadRequest)
					return
				}
				var input struct {
					Claude struct {
						Credential map[string]any `json:"credential"`
					} `json:"claude"`
				}
				if err := json.Unmarshal(body, &input); err != nil {
					t.Error(err)
				}
				installed = input.Claude.Credential
			}
			_, _ = w.Write([]byte(`{"ok":true,"providers":["claude"]}`))
		}))
		runner := srRunner{client: server.Client(), out: io.Discard, errOut: io.Discard}
		err := runner.uploadServerClaudeAccount(t.Context(), srServerConfig{Name: "team", URL: server.URL, AccountImportToken: "scoped"}, "work",
			agentclaude.CredentialInfo{AccessToken: "fake-access", RefreshToken: "fake-refresh", RefreshTokenExpiresAt: 1798456746577})
		server.Close()
		if err != nil || installed["refreshToken"] != "fake-refresh" {
			t.Fatalf("older=%v: installed %v, err %v", older, installed, err)
		}
		if _, dated := installed["refreshTokenExpiresAt"]; dated == older {
			t.Errorf("older=%v: date sent = %v", older, dated)
		}
	}
}
