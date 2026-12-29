package proxy

import (
	"net/http"
	"strings"
	"sync"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// nameUnknownModel says once of each model that is not in the table (internal/models) what it is taken for. A client chooses
// the name, so no more than a few are kept.
func (s Server) nameUnknownModel(provider accounts.Provider, model string) {
	if provider != accounts.ProviderClaude && provider != accounts.ProviderCodex || model == "" || len(model) > 100 || models.Listed(model) || s.Logger == nil {
		return
	}
	unknownModels.Lock()
	defer unknownModels.Unlock()
	if unknownModels.said[model] || len(unknownModels.said) >= 64 {
		return
	}
	unknownModels.said[model] = true
	s.Logger.Warn("a model that internal/models/table.go does not have: it works by its family, and its tokens have no price",
		"provider", string(provider), "model", model, "pool", models.Pool(model))
}

var unknownModels = struct {
	sync.Mutex
	said map[string]bool
}{said: map[string]bool{}}

// sideChannelRequest reports a request that carries a conversation's key but is
// not one of its model turns: Codex analytics-events and MCP posts, Claude
// count_tokens. It may READ the conversation's placement (its pin, its peer
// hold) and never WRITE it. Measured on the box 2026-09-17..24: 49,724 Codex
// analytics POSTs on the thread key against 39,407 model turns, and 2,029 of
// 4,893 account moves were made by them; an unpinned one could also hand the
// whole thread to the peer with a hold the next turn then followed.
//
// Not side, and routed exactly as before:
//   - `fallback:` keys: not a conversation. Codex collapses them all into one
//     codex:fallback pin, which is what keeps the identity calls (wham,
//     plugins) on one account.
//   - /backend-api/files*: an uploaded file is visible only to the account
//     that took it, so an upload must keep placing the conversation.
//   - websocket upgrades and model POSTs (poolModelTurnRequest).
//   - providers other than Codex and Claude.
//
// agentType is deliberately not consulted: a model turn is one because of the
// pool serving it and the endpoint it hits. Session leases always run as agent
// "pi", and any client may name its own namespace (X-Subrouter-Agent:
// opencode, gemini, ...) that providerForAgent sends to the Codex pool; judged
// by agent name (activeSessionRequest, which only knows codex and claude)
// every one of their model turns read as side -- never pinned, re-Picked on
// every turn, the comparator never asked.
func sideChannelRequest(provider accounts.Provider, agentType, sessionID string, r *http.Request) bool {
	if provider != accounts.ProviderCodex && provider != accounts.ProviderClaude {
		return false
	}
	if r == nil || sessionID == "" || session.Unnamed(sessionID) {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/backend-api/files") {
		return false
	}
	return !poolModelTurnRequest(provider, r)
}

// poolModelTurnRequest reports a model turn on the Codex or Claude pool, by the
// pool and the endpoint alone: a websocket upgrade, or a POST to the pool's
// model endpoint (Codex responses and compact, Claude messages -- not
// count_tokens).
func poolModelTurnRequest(provider accounts.Provider, r *http.Request) bool {
	if websocket.IsWebSocketUpgrade(r) {
		return true
	}
	if r.Method != http.MethodPost {
		return false
	}
	switch provider {
	case accounts.ProviderCodex:
		return codexResponsePath(r.URL.Path)
	case accounts.ProviderClaude:
		return claudeMessagesPath(r.URL.Path)
	}
	return false
}

func activeSessionRequest(agentType string, r *http.Request) bool {
	if r == nil {
		return false
	}
	if websocket.IsWebSocketUpgrade(r) {
		return true
	}
	if r.Method != http.MethodPost {
		return false
	}
	switch session.NormalizeAgentType(agentType) {
	case "codex":
		return codexResponsePath(r.URL.Path)
	case "claude":
		// Without these activeSessionCountsByAccount is empty for every Claude
		// account, and each takes any number of sessions.
		return claudeMessagesPath(r.URL.Path)
	}
	return false
}

// claudeMessagesPath matches the model-invoking Claude endpoints. The match is
// exact so that siblings under the same prefix, notably
// /v1/messages/count_tokens, do not read as a turn: counting tokens neither
// consumes quota nor refreshes the upstream prompt cache.
func claudeMessagesPath(path string) bool {
	return path == "/v1/messages" || path == "/messages"
}

func codexResponsePath(path string) bool {
	switch path {
	case "/responses", "/v1/responses", "/responses/compact", "/v1/responses/compact",
		"/backend-api/codex/responses", "/backend-api/codex/responses/compact":
		return true
	default:
		return false
	}
}

func chatGPTBackendPath(path string) bool {
	_, ok := stripChatGPTBackendPath(path)
	return ok
}
