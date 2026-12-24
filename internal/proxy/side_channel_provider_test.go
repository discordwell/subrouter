package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// A model turn is a model turn because of the pool it is served from and the
// endpoint it hits, not because of the name the client put in its agent
// namespace. Session leases always run as agent "pi" (on the Codex or the
// Claude pool), and any client may send an explicit X-Subrouter-Agent
// ("opencode", "gemini", ...) that providerForAgent routes to the Codex pool.
// Deciding by agent name classified every one of their model turns as a side
// request: never pinned, re-Picked on every turn, the comparator never asked.

func TestSideChannelRequestClassifiesModelTurnsByProvider(t *testing.T) {
	const codex, claude = accounts.ProviderCodex, accounts.ProviderClaude
	for _, tc := range []struct {
		name         string
		provider     accounts.Provider
		method, path string
		side         bool
	}{
		{"codex turn", codex, http.MethodPost, "/v1/responses", false},
		{"codex compact", codex, http.MethodPost, "/v1/responses/compact", false},
		{"codex backend turn", codex, http.MethodPost, "/backend-api/codex/responses", false},
		{"codex websocket turn", codex, "upgrade", "/v1/responses", false},
		{"claude turn", claude, http.MethodPost, "/v1/messages", false},
		// A file is visible only to the account that took it.
		{"codex file upload", codex, http.MethodPost, "/backend-api/files", false},
		{"codex analytics", codex, http.MethodPost, codexAnalyticsPath, true},
		{"claude count_tokens", claude, http.MethodPost, "/v1/messages/count_tokens", true},
		{"claude path on the codex pool", codex, http.MethodPost, "/v1/messages", true},
		{"codex path on the claude pool", claude, http.MethodPost, "/v1/responses", true},
		{"codex GET without upgrade", codex, http.MethodGet, "/v1/responses", true},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.method == "upgrade" {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
		} else {
			r.Method = tc.method
		}
		if got := sideChannelRequest(tc.provider, "pi", sideThread, r); got != tc.side {
			t.Errorf("%s: sideChannelRequest = %v, want %v", tc.name, got, tc.side)
		}
	}
}
