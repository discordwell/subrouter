package proxy

import (
	"net/http"
	"slices"
	"time"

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

// noteMainModel records model as the session's main model and returns the
// session's record before that. A write that fails is logged and reads as
// none recorded.
func (s Server) noteMainModel(agentType, sessionID, model string) session.Assignment {
	var on session.Place
	if p, hold, held := s.peerHold(session.ScopedSessionKey(agentType, sessionID)); held {
		on = session.Place{Account: hold.Account, On: p.name()}
	}
	was, err := s.Sessions.NoteMainModel(agentType, sessionID, model, on)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Warn("session main model not saved",
				"agent", agentType, "session", sessionID, "model", model, "error", err)
		}
		return session.Assignment{}
	}
	return was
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
//
// A model that the session ran within the hour still has its cache where it was
// served, so the session goes back there (sendBack, PATCHES §114.3).

// mainModelRelease is one session released by a main model change: the pool
// models, and where the session was, a peer's hold or else its local pin.
type mainModelRelease struct {
	agentType, sessionID  string
	from, to              string
	fromAccount, fromPeer string
}

// releaseOnMainModelChange records model as the session's main model, releases
// the session when another one was recorded before, and returns what it released.
// It ends the session's hold on every peer; the caller's selection re-ranks
// the local pin (accountSelectionOptions.mainModelChanged). Nil, releasing
// nothing: no model was recorded before, the same one was, the session went back
// to where model was served, or the chat waits for a box.
func (s Server) releaseOnMainModelChange(agentType, sessionID, model string) *mainModelRelease {
	was := s.noteMainModel(agentType, sessionID, model)
	if was.MainModel == "" || was.MainModel == model {
		return nil
	}
	if was.Waiting != nil {
		// A chat waiting for a box that was found down is placed by its wait
		// (resumeWaitingRefugee, PATCHES §67).
		return nil
	}
	if s.sendBack(agentType, sessionID, model, was) {
		return nil
	}
	release := &mainModelRelease{agentType: agentType, sessionID: sessionID, from: was.MainModel, to: model, fromAccount: was.AccountID}
	key := session.ScopedSessionKey(agentType, sessionID)
	if p, hold, held := s.peerHold(key); held {
		release.fromPeer, release.fromAccount = p.name(), hold.Account
		s.clearHoldElsewhere(key, nil)
	}
	return release
}

// changesMainModel: the turn is on another main model than the chat's last one.
func (s Server) changesMainModel(r *http.Request, provider accounts.Provider, agentType, sessionID, model string) bool {
	main := s.mainModelOfTurn(r, provider, sessionID, model, false)
	if main == "" {
		return false
	}
	chat, _ := s.Sessions.Get(agentType, sessionID)
	return chat.MainModel != "" && chat.MainModel != main
}

// sendBack puts a session, a chat or a fork of it, where chat was served on model
// within the hour, and reports whether it was. From there it goes on, and
// leaves, as any warm session does.
func (s Server) sendBack(agentType, sessionID, model string, chat session.Assignment) bool {
	to, ok := chat.Warm(time.Now())[model]
	if !ok || to.Account == "" {
		return false
	}
	key := session.ScopedSessionKey(agentType, sessionID)
	var box *RemotePool
	if to.On != "" {
		peers := s.peers()
		i := slices.IndexFunc(peers, func(p *RemotePool) bool { return p.name() == to.On })
		if i < 0 {
			return false
		}
		box = peers[i]
		box.delegations.set(key, time.Now(), remotePoolDelegationTTLFor(agentType), to.Account, to.On)
	} else if _, err := s.Sessions.Put(agentType, sessionID, to.Account, ""); err != nil {
		return false
	}
	s.clearHoldElsewhere(key, box)
	s.ActiveSessions.Begin(agentType, sessionID)() // a fork was never seen here under its own id, and would read as idle
	s.noteChosen(agentType, sessionID, session.Chosen{Place: to.Place, Why: "it has the chat's cache for this model", Left: leftWords[string(accountMoveMainModel)]})
	if s.Logger != nil {
		s.Logger.Info("session went back to the account that served its model",
			"agent", agentType, "session", sessionID, "model", model, "account", to.Account, "remote", to.On)
	}
	return true
}

// remembersModels reports that this daemon alone knows where another model of the chat
// was served within the hour. Until then it hands the chat to no other box, nor a
// fork of it, and passes their turns on instead.
func (s Server) remembersModels(agentType, sessionID string) bool {
	if s.Sessions == nil {
		return false
	}
	if parent, _, ok := subagentOfSession(sessionID); ok {
		sessionID = parent
	}
	chat, _ := s.Sessions.Get(agentType, sessionID)
	return len(chat.Warm(time.Now())) > 0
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
