package proxy

import (
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/session"
)

// A Claude Code subagent is placed on its own (PATCHES §115, §141). Owner,
// 2026-11-28: "yeah I would really like to have subagents placed separately!"
//
// A subagent's turns carry its session's id, so they used to ride on the
// account the session was pinned or held to, and a session's whole fan-out
// spent one account. Now a subagent's turn is served under its own session id, "<session>:agent-<agent
// id>", in the same session store and hold table as any session: its first
// turn is ranked as a new session's on its own model's pool, across the local
// accounts and every peer, and its later turns stay on the account that took
// it. The main thread's pin, hold and main model are not touched.
//
// The handler rewrites its session id and nothing else, so every placement
// path keys the subagent by it, and forwardToPeer sends it to the peer as
// X-Subrouter-Session, which a peer of any version keys its own pin by. Only
// the daemon the client talks to decides: a peer serves a forwarded turn
// under the key it was sent, so an older origin's subagent turn stays on the
// parent's key and target, and the older origin's hold does not move.
//
// Two ride on their session: a fork, which starts from the session's own
// cached prompt, and a subagent of a session with no main model recorded (§71
// covers its Fable turn). When the session goes on with another model, a fork
// stays where its own was served (sendBack).

// subagentOwnPlacementOff is §115's switch for this process: the zero value
// is on. The daemon sets it once at startup from
// SUBROUTER_SUBAGENT_OWN_PLACEMENT.
var subagentOwnPlacementOff atomic.Bool

// SetSubagentOwnPlacement turns §115 on or off for this process. Off, every
// subagent turn rides on its session.
func SetSubagentOwnPlacement(on bool) {
	subagentOwnPlacementOff.Store(!on)
}

// SubagentOwnPlacement reports whether §115 is on.
func SubagentOwnPlacement() bool {
	return !subagentOwnPlacementOff.Load()
}

const (
	subagentSessionInfix  = ":agent-"
	subagentIDMaxLength   = 128
	subagentPlacedMessage = "claude subagent placed on its own"
	claudeForkAgentType   = "fork"
)

// subagentSessionID is the session id a subagent is placed under.
func subagentSessionID(sessionID, agentID string) string {
	return sessionID + subagentSessionInfix + agentID
}

// subagentOfSession splits a subagent's session id into its session's id and
// its agent id. ok is false for any other id.
func subagentOfSession(sessionID string) (parent, agentID string, ok bool) {
	index := strings.LastIndex(sessionID, subagentSessionInfix)
	if index <= 0 {
		return "", "", false
	}
	parent, agentID = sessionID[:index], sessionID[index+len(subagentSessionInfix):]
	if !placeableSubagentID(agentID) {
		return "", "", false
	}
	return parent, agentID, true
}

// placeableSubagentID reports an agent id that may become part of a session
// id: 1 to 128 characters from [A-Za-z0-9._-]. The id travels in a header
// value and keys the store and the hold table, so any other id rides on its
// session.
func placeableSubagentID(agentID string) bool {
	if agentID == "" || len(agentID) > subagentIDMaxLength {
		return false
	}
	for _, c := range agentID {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// subagentPlacement is one subagent turn placed on its own, and what its log
// line names.
type subagentPlacement struct {
	agentType string
	parent    string
	agentID   string
	// agentKind is the client's X-Claude-Code-Agent-Type.
	agentKind string
	mainModel string
	model     string
	session   string
	// placedBefore: the subagent's session had a pin or a hold before this
	// turn.
	placedBefore bool
}

// subagentOwnPlacement reports whether the request is a subagent's turn to
// place on its own, and under which session. poolModel is the turn's pool
// model (claudePoolModel). placedElsewhere is a turn something else placed,
// as mainModelOfTurn reads it.
func (s Server) subagentOwnPlacement(r *http.Request, provider accounts.Provider, agentType, sessionID, poolModel string, sideChannel, placedElsewhere bool) (subagentPlacement, bool) {
	if !SubagentOwnPlacement() || s.Sessions == nil || provider != accounts.ProviderClaude || sideChannel || placedElsewhere ||
		sessionID == "" || remotePoolInboundHop(r) != 0 || !poolModelTurnRequest(provider, r) {
		return subagentPlacement{}, false
	}
	agentID := claudeSubagentID(r)
	if !placeableSubagentID(agentID) {
		return subagentPlacement{}, false
	}
	derived := subagentSessionID(sessionID, agentID)
	chat, _ := s.Sessions.Get(agentType, sessionID)
	placed := s.subagentPlaced(agentType, derived)
	agentKind := strings.TrimSpace(r.Header.Get("X-Claude-Code-Agent-Type"))
	if !placed && (chat.MainModel == "" || agentKind == claudeForkAgentType) && !s.sendBack(agentType, derived, poolModel, chat) {
		return subagentPlacement{}, false
	}
	return subagentPlacement{
		agentType: agentType, parent: sessionID, agentID: agentID,
		agentKind: agentKind,
		mainModel: chat.MainModel, model: poolModel, session: derived, placedBefore: placed,
	}, true
}

// subagentPlaced reports a subagent's session with a placement of its own: a
// local pin or a live hold on a peer.
func (s Server) subagentPlaced(agentType, sessionID string) bool {
	if assignment, ok := s.Sessions.Get(agentType, sessionID); ok && assignment.AccountID != "" {
		return true
	}
	_, _, held := s.peerHold(session.ScopedSessionKey(agentType, sessionID))
	return held
}

// noteSubagentPlaced logs where a subagent's first placed turn went: its
// hold's peer and account, else its local pin. A turn that placed nothing,
// and every later turn, logs nothing.
func (s Server) noteSubagentPlaced(p subagentPlacement) {
	if p.placedBefore || s.Logger == nil {
		return
	}
	fields := []any{"agent", p.agentType, "session", p.parent, "agent_id", p.agentID, "agent_type", p.agentKind,
		"main_model", p.mainModel, "model", p.model, "subagent_session", p.session}
	if peer, hold, held := s.peerHold(session.ScopedSessionKey(p.agentType, p.session)); held {
		fields = append(fields, "account", hold.Account, "remote", peer.name())
	} else if assignment, ok := s.Sessions.Get(p.agentType, p.session); ok && assignment.AccountID != "" {
		fields = append(fields, "account", assignment.AccountID)
	} else {
		return
	}
	s.Logger.Info(subagentPlacedMessage, fields...)
}

// withSubagentParents names each Claude subagent row's session and agent id.
func withSubagentParents(views []sessionView) []sessionView {
	for i := range views {
		if session.NormalizeAgentType(views[i].AgentType) != string(accounts.ProviderClaude) {
			continue
		}
		if parent, agentID, ok := subagentOfSession(views[i].SessionID); ok {
			views[i].ParentSessionID, views[i].AgentID = parent, agentID
		}
	}
	return views
}
