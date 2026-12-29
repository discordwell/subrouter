package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// A Claude Code status line script reads warm_idle_seconds to show
// when a session goes unlinked, and falls back to 70 minutes when the key is
// missing or is not a top-level integer from 60 to 86400 (PATCHES §67).
func TestHealthReportsTheWarmIdleWindowTheStatusLineReads(t *testing.T) {
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, nil, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	req := httptest.NewRequest(http.MethodGet, "/_subrouter/health", nil)
	req.RemoteAddr = "127.0.0.1:4321"
	resp := httptest.NewRecorder()
	Server{AccountRef: ref}.Handler().ServeHTTP(resp, req)
	var body struct {
		WarmIdleSeconds int `json:"warm_idle_seconds"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil || body.WarmIdleSeconds < 60 || body.WarmIdleSeconds > 86400 {
		t.Fatalf("health: %v, want warm_idle_seconds from 60 to 86400 in %s", err, resp.Body)
	}
}
