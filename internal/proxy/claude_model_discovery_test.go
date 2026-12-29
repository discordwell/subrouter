package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// Claude Code and Anthropic go ahead of subrouter: a list of models with one that nobody knows, a turn of it, fields and
// betas of tomorrow such as the safeguards of the auto mode, and a refusal of the list. Each passes to the byte both
// ways, and only the login is put in.
func TestWhatSubrouterDoesNotKnowPassesAsItIs(t *testing.T) {
	for _, row := range []struct {
		request, sent, answer string
		status                int
	}{
		{"GET /v1/models?limit=1000&after_id=cursor", "", `{"data":[{"id":"claude-future-family-99", "capabilities":{"future_feature":true}}],"has_more":true}`, 200},
		{"GET /v1/models?limit=1000&after_id=cursor", "", `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`, 503},
		{"POST /v1/messages", `{"model":"claude-future-family-99", "safeguards":[{"type":"dangerous_tool_use","classifier_context":{"permission_mode":"auto"}}],"messages":[]}`,
			`{"id":"msg_1", "type":"message","safeguard_results":[{"type":"dangerous_tool_use","status":{"type":"available"}}]}`, 200},
	} {
		var came, sent string
		anthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			came, sent = strings.Join([]string{r.Method + " " + r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Anthropic-Version"), r.Header.Get("Anthropic-Beta")}, "|"), string(body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(row.status)
			_, _ = io.WriteString(w, row.answer)
		}))
		server := Server{ClaudeUpstream: mustURL(t, anthropic.URL), Sessions: newSessionStore(t), MaxBodyBytes: 1 << 20,
			Accounts: []accounts.Account{{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "pooled"}}}
		method, path, _ := strings.Cut(row.request, " ")
		request, client := requestFromHere(method, path, strings.NewReader(row.sent)), httptest.NewRecorder()
		request.Header = http.Header{"Content-Type": {"application/json"}, "X-Subrouter-Agent": {"claude"}, "Anthropic-Version": {"2023-06-01"}, "Anthropic-Beta": {"dangerous-tool-use-2026-09-03", "custom-future-beta"}}
		server.Handler().ServeHTTP(client, request)
		anthropic.Close()
		if want := row.request + "|Bearer pooled|2023-06-01|dangerous-tool-use-2026-09-03,custom-future-beta,oauth-2025-04-20"; came != want || sent != row.sent {
			t.Errorf("Anthropic gets %s with %s, want %s with %s", came, sent, want, row.sent)
		}
		if client.Code != row.status || client.Body.String() != row.answer {
			t.Errorf("%s: the client gets %d %s, want %d %s", row.request, client.Code, client.Body, row.status, row.answer)
		}
	}
}
