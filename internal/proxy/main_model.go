package proxy

import (
	"net/http"
	"sync/atomic"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/session"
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

// A change of the main model releases the session from its account. Owner,
// 2026-11-28: "so when I change the model, it should trigger unlocking the
// account!"
//
// The provider keeps a prompt cache per model, so a turn on a new model finds
// none on the account that served the old one, and moving it costs nothing a
// stay would not. The turn is placed as a cold session is: its local pin and
// any peer hold do not keep it, and it is ranked across the local accounts and
// every peer on the new model's pool (forcedSwitch's path). When the ranking
// picks the account the session was on, it stays.

var releaseOnModelChangeOff atomic.Bool

// SetReleaseOnModelChange turns §114's release on or off for this process
// (SUBROUTER_RELEASE_ON_MODEL_CHANGE). Off, the main model is still recorded.
func SetReleaseOnModelChange(on bool) { releaseOnModelChangeOff.Store(!on) }

// ReleaseOnModelChange reports whether §114's release is on.
func ReleaseOnModelChange() bool { return !releaseOnModelChangeOff.Load() }

// mainModelRelease is one session released by a main model change: the pool
// models, and where the session was, a peer's hold or else its local pin.
type mainModelRelease struct {
	agentType, sessionID  string
	from, to              string
	fromAccount, fromPeer string
}

// releaseOnMainModelChange releases the session when model is not previous,
// the main model recorded before this turn, and returns what it released.
// It ends the session's hold on every peer; the caller's selection re-ranks
// the local pin (accountSelectionOptions.mainModelChanged). Nil, releasing
// nothing: no model was recorded before, the same one was, the chat waits for
// a box, or the release is off.
func (s Server) releaseOnMainModelChange(agentType, sessionID, previous, model string) *mainModelRelease {
	if previous == "" || previous == model || !ReleaseOnModelChange() {
		return nil
	}
	assignment, _ := s.Sessions.Get(agentType, sessionID)
	if assignment.Waiting != nil {
		// A chat waiting for a box that was found down is placed by its wait
		// (resumeWaitingRefugee, PATCHES §67).
		return nil
	}
	release := &mainModelRelease{agentType: agentType, sessionID: sessionID, from: previous, to: model, fromAccount: assignment.AccountID}
	key := session.ScopedSessionKey(agentType, sessionID)
	if p, hold, held := s.peerHold(key); held {
		release.fromPeer, release.fromAccount = p.name(), hold.Account
		s.clearHoldElsewhere(key, nil)
	}
	return release
}

const mainModelReleaseMessage = "session released on main model change"

// logMainModelRelease logs the turn's release, once, with where the turn was
// placed: a peer's account, a local account, or neither.
func (s Server) logMainModelRelease(turn *remotePoolTurn, toAccount, toPeer string) {
	if turn == nil {
		return
	}
	turn.mu.Lock()
	release := turn.mainModelRelease
	turn.mainModelRelease = nil
	turn.mu.Unlock()
	if release == nil || s.Logger == nil {
		return
	}
	fields := []any{"agent", release.agentType, "session", release.sessionID,
		"from_model", release.from, "to_model", release.to, "from_account", release.fromAccount}
	if release.fromPeer != "" {
		fields = append(fields, "from_peer", release.fromPeer)
	}
	fields = append(fields, "to_account", toAccount)
	if toPeer != "" {
		fields = append(fields, "to_peer", toPeer)
	}
	s.Logger.Info(mainModelReleaseMessage, fields...)
}
