package proxy

import (
	"net/http"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/session"
	"github.com/gorilla/websocket"
)

// claudePoolModel canonicalizes a Claude request model to the quota-pool
// family stamped on usage windows, so "claude-opus-4-8" and
// "claude-opus-4-8[1m]" both resolve to the opus weekly pool. Non-Claude and
// unrecognized models pass through unchanged (strict generic matching).
func claudePoolModel(model string) string {
	lower := strings.ToLower(strings.TrimSpace(model))
	// Claude's model IDs are either one of the known aliases (for example,
	// "opus") or versioned IDs beginning with the canonical family prefix.
	// Do not use substring matching: a third-party model such as
	// "third-party-fable-preview" must not consume the Fable quota pool.
	for _, family := range []struct {
		feature   string
		behavesAs string
	}{
		{agentclaude.FableFeature, "fable"},
		{agentclaude.OpusFeature, "opus"},
		{agentclaude.SonnetFeature, "sonnet"},
	} {
		if lower == family.feature || lower == family.behavesAs || strings.HasPrefix(lower, family.feature+"-") {
			return family.feature
		}
	}
	// Any other Claude model (Haiku, and a family Anthropic adds before this
	// learns its name) is the other pool, ranked on what Anthropic admits it
	// to rather than refused with the families' spent week (PATCHES §130).
	if lower == "haiku" || strings.HasPrefix(lower, "claude-") {
		return agentclaude.OtherFeature
	}
	return model
}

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
		// Claude turns were invisible here until now, which left
		// activeSessionCountsByAccount empty for every Claude account and so
		// held Score.LiveSessions at zero -- making the endgame concurrency
		// taper unreachable for the provider it was written for.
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
