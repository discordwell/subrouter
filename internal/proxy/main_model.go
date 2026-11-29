package proxy

import (
	"net/http"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// A session's main model is the pool model the client asked for on its last
// main-thread model turn (session.Assignment.MainModel), kept with the
// session's record so it outlives a restart, a deploy and a handover.

// claudeMainPoolModel is the pool a Claude model counts as when it is a
// session's main model: Fable, Opus or Sonnet, as selection names their
// pools (claudePoolModel). Any other model, Haiku included, is none. Claude
// Code sends small Haiku requests on the main thread between turns (titles,
// summaries), and nothing but the model tells them from a main-thread turn:
// no subagent header (claudeSubagentRequest), the same endpoint and the same
// session.
func claudeMainPoolModel(model string) string {
	switch pool := claudePoolModel(model); pool {
	case agentclaude.FableFeature, agentclaude.OpusFeature, agentclaude.SonnetFeature:
		return pool
	}
	return ""
}

// mainModelOfTurn is the main model a request sets for its session, or "" for
// a request that sets none. Only a main-thread model turn sets one: a Claude
// Messages POST of a session that is not a subagent's and that this daemon
// places itself. placedElsewhere is a turn something else placed: a caller's
// account pin, a peer's target (the origin daemon decided), a session lease
// or a credential broker, and the X-Subrouter-No-Retry canary.
func (s Server) mainModelOfTurn(r *http.Request, provider accounts.Provider, sessionID, model string, placedElsewhere bool) string {
	if s.Sessions == nil || provider != accounts.ProviderClaude || placedElsewhere || sessionID == "" ||
		!poolModelTurnRequest(provider, r) || claudeSubagentRequest(r) {
		return ""
	}
	return claudeMainPoolModel(model)
}

// noteMainModel records model as the session's main model and returns the one
// recorded before it, "" for none. A write that fails is logged and reads as
// none recorded.
func (s Server) noteMainModel(agentType, sessionID, model string) string {
	previous, err := s.Sessions.NoteMainModel(agentType, sessionID, model)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Warn("session main model not saved",
				"agent", agentType, "session", sessionID, "model", model, "error", err)
		}
		return ""
	}
	return previous
}

// sessionMainModel is the session's main model and whether one is recorded.
func (s Server) sessionMainModel(agentType, sessionID string) (string, bool) {
	if s.Sessions == nil {
		return "", false
	}
	assignment, ok := s.Sessions.Get(agentType, sessionID)
	return assignment.MainModel, ok && assignment.MainModel != ""
}
