package proxy

import (
	"net/http"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/session"
)

// A subagent's Fable turn pins to Opus. Owner, 2026-11-20: "Ideally, it
// doesn't switch. It just pins to Opus. The only thing that forces you to
// move to a Fable box is if you're switching the main model from Opus [to]
// Fable."
//
// A subagent shares its session with the main thread, so moving the session
// for a subagent's Fable turn moves the main thread too, onto a cold cache.
// Measured 2026-11-20 (session 5b3cd8a6): the session was held on the box
// account sixteen (Fable 100 % spent, week 73 %); a subagent's Fable turn was
// refused there, the hold ended, the turn was re-ranked onto another box
// account with Fable left, and the main thread's next turn followed it there
// and resent its whole conversation.
//
// So a subagent's Fable turn in a session pinned to an account whose Fable
// meter is spent, but which still serves Opus, is served as Opus on that same
// account, and the pin stays. On a peer-held session (serveHeldAttempt) that
// is decided before sending, from the peer's cached per-pool verdicts, or
// after the peer refuses the Fable turn as exhausted. On a local pin
// (pinSubagentFableToOpus) the request is rewritten before selection, which
// then keeps the session on its account on the Opus pool. Any other Fable
// turn held there is served as Opus only while no account has Fable left
// (PATCHES §116), and every other model's turn routes as before.
//
// With PATCHES §115 on, a subagent is placed on its own
// (subagent_placement.go) and never reaches this rewrite. The rewrite still
// covers §115 switched off, a fork, and a session with no main model
// recorded.
//
// The rewrite is claudeOpusBody: only the top-level model changes, so the
// conversation's earlier Fable thinking blocks travel unchanged, as on every
// §11 substitution. Anthropic documents that Opus does not read a Fable
// thinking block and drops it from the prompt, unbilled, instead of failing
// the request, so the Opus turn runs without that reasoning. No test here
// exercises that; it is the API's behaviour, not this code's.

// claudeSubagentRequest reports a request Claude Code sent for a subagent. It
// sends X-Claude-Code-Agent-Id (with X-Claude-Code-Agent-Type, for example
// workflow-subagent) on every subagent request and neither on the main
// thread's (measured in captured traffic, 2026-11-20).
func claudeSubagentRequest(r *http.Request) bool {
	return r != nil && claudeSubagentID(r) != ""
}

func claudeSubagentID(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("X-Claude-Code-Agent-Id"))
}

const claudeSubagentFableAsOpusMessage = "claude subagent fable served as opus on pinned account"

// pinSubagentFableToOpus rewrites a subagent's Fable turn to Opus in place
// (rewriteRequestToClaudeOpus) when its session is pinned, warm, to a local
// account whose Fable pool is spent and whose Opus pool is neither spent nor
// evicted: an account that awaits its reset gets Fable back with it. It reports
// whether it rewrote; the caller then routes the turn on the Opus pool. A session
// held on a peer is left to serveHeldTurn: its local pin is only a placeholder. A
// cold session has no cache to keep, and selection re-ranks it on any turn (P9), so
// its Fable turn goes where Fable is left.
func (s Server) pinSubagentFableToOpus(r *http.Request, agentType, sessionID string) bool {
	if s.Sessions == nil || !s.sessionWarm(agentType, sessionID) {
		return false
	}
	if _, elsewhere := s.livesOn(agentType, sessionID); elsewhere {
		return false
	}
	assignment, ok := s.Sessions.Get(agentType, sessionID)
	if !ok {
		return false
	}
	account, ok := findAccount(filterAccountsForProvider(s.accountListContext(r.Context()), accounts.ProviderClaude), assignment.AccountID)
	if !ok || account.AuthMode != accounts.AuthModeOAuth {
		return false
	}
	model := session.ExtractModel(r, s.MaxBodyBytes)
	standIn, _ := models.StandIn(model)
	scoreProvider, opus := schedulerAccountProvider(account.Provider), s.selectionScheduler(models.Pool(standIn), "")
	if !s.selectionScheduler(models.Pool(model), "").Exhausted(scoreProvider, account.ID) ||
		opus.Exhausted(scoreProvider, account.ID) || opus.Evicted(scoreProvider, account.ID) {
		return false
	}
	from, to, _, ok := s.rewriteRequestToClaudeOpus(r)
	if !ok {
		return false
	}
	if s.Logger != nil {
		s.Logger.Info(claudeSubagentFableAsOpusMessage,
			"agent", agentType, "session", sessionID, "agent_id", claudeSubagentID(r),
			"account", account.ID, "path", "local_pin", "from_model", from, "to_model", to)
	}
	return true
}
