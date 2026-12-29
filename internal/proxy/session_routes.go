package proxy

import (
	"net/http"
	"sort"
	"strings"

	"github.com/discordwell/subrouter/session"
)

// SessionView is a row of /_subrouter/sessions: an assignment plus where it is ACTUALLY being served.
//
// Assignment alone is misleading for a delegated session: it names the account
// local selection chose before the request left, which is not the account that
// answered. Callers reading this to say "you are on X" were reporting a
// placeholder.
//
// A session a peer serves with no local assignment is listed from its hold
// alone: served_by "remote", account_id empty (PATCHES §49).
type SessionView struct {
	session.Assignment
	// Active reports a turn in flight on this daemon right now (the same
	// field upstream's sessionAdminView carries, so its readers keep working).
	Active bool `json:"active"`
	// ServedBy is "local" or "remote". Empty means never observed serving.
	ServedBy string `json:"served_by,omitempty"`
	// ServedAccount is the peer's account when delegated. Empty against a peer
	// too old to name it -- honestly unknown rather than wrongly local.
	ServedAccount string `json:"served_account,omitempty"`
	ServedPeer    string `json:"served_peer,omitempty"`
	// A subagent placed on its own names its session and agent id (§115).
	ParentSessionID string `json:"parent_session_id,omitempty"`
	AgentID         string `json:"agent_id,omitempty"`
}

// handleSessions lists assignments (GET) or drops one (DELETE, upstream's
// admin repair for a session stuck on the wrong account). Admin-only: it is
// not mounted on the public listener unless serve runs with public_admin
// (PATCHES §43.1), and then only a named admin-role token opens it.
func (s Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// Optional filters let a client's status line ask about one session
		// without transferring the whole retained assignment list (#429).
		filterAgent := session.NormalizeAgentType(r.URL.Query().Get("agent_type"))
		filterSession := strings.TrimSpace(r.URL.Query().Get("session_id"))
		views := withSubagentParents(s.sessionViews())
		if filterAgent != "" || filterSession != "" {
			filtered := views[:0]
			for _, view := range views {
				if filterAgent != "" && session.NormalizeAgentType(view.AgentType) != filterAgent {
					continue
				}
				if filterSession != "" && session.StickySessionID(view.AgentType, view.SessionID) != session.StickySessionID(view.AgentType, filterSession) {
					continue
				}
				filtered = append(filtered, view)
			}
			views = filtered
		}
		writeJSON(w, views)
	case http.MethodDelete:
		agentType := strings.TrimSpace(r.URL.Query().Get("agent_type"))
		sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
		if agentType == "" || sessionID == "" {
			http.Error(w, "agent_type and session_id are required", http.StatusBadRequest)
			return
		}
		deleted, err := s.Sessions.Delete(agentType, sessionID)
		if err != nil {
			http.Error(w, "delete session assignment", http.StatusInternalServerError)
			return
		}
		if !deleted {
			http.Error(w, "session assignment not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s Server) sessionViews() []SessionView {
	assignments := s.Sessions.All()
	out := make([]SessionView, 0, len(assignments))
	// Accounts is the static list; AccountRef is the live one when configured.
	// A nil/empty view leaves the map empty, which reports "unknown" rather
	// than mislabelling every session -- absence of knowledge, not of accounts.
	local := map[string]bool{}
	for _, acct := range s.Accounts {
		local[acct.ID] = true
	}
	if s.AccountRef != nil {
		for _, acct := range s.AccountRef.All() {
			local[acct.ID] = true
		}
	}
	holds := s.peerHolds()
	assigned := make(map[string]bool, len(assignments))
	for _, assignment := range assignments {
		view := SessionView{
			Assignment: assignment,
			Active:     s.activeSession(assignment.AgentType, assignment.SessionID),
		}
		key := session.ScopedSessionKey(assignment.AgentType, assignment.SessionID)
		assigned[key] = true
		// Whichever peer holds it (PATCHES §31, D0): the hold names that
		// peer, so served_peer is the peer that actually serves it.
		switch delegation, ok := holds[key]; {
		case ok:
			view.ServedBy = "remote"
			view.ServedAccount = delegation.Account
			view.ServedPeer = delegation.Peer
			if assignment.AccountID == "" {
				// The hold is the session's only placement, as below.
				view.UpdatedAt = delegation.Until.Add(-remotePoolDelegationTTLFor(assignment.AgentType)).UTC()
			}
		case local[assignment.AccountID]:
			view.ServedBy = "local"
		default:
			// The store names an account this daemon does not have, and no live
			// delegation explains it -- an assignment left behind after the
			// account moved to a peer, or after a delegation expired. We do not
			// know where this session is served, and saying "local" would put a
			// pool member's name on a request this pool never handled. Unknown
			// is the honest answer.
			view.ServedBy = ""
		}
		out = append(out, view)
	}
	// A session a peer serves with NO local assignment (PATCHES §49): with no
	// local account for its provider, selection never pins it and every turn
	// is forwarded, so the hold is the session's only record. account_id stays
	// empty -- no local account is involved -- and updated_at is the hold's
	// last set or touch. created_at is the zero time: the daemon keeps no start
	// time for a held session.
	//
	// Not on a tenant server: it copies the base daemon's peers, and holds are
	// keyed by session alone, so the list would name other tenants' and the
	// operator's sessions (PATCHES §49.3).
	if s.tenantControlAuthorized {
		return out
	}
	keys := make([]string, 0, len(holds))
	for key := range holds {
		if !assigned[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		hold := holds[key]
		agentType, sessionID, _ := strings.Cut(key, ":")
		out = append(out, SessionView{
			Assignment: session.Assignment{
				AgentType: agentType,
				SessionID: sessionID,
				UpdatedAt: hold.Until.Add(-remotePoolDelegationTTLFor(agentType)).UTC(),
			},
			Active:        s.activeSession(agentType, sessionID),
			ServedBy:      "remote",
			ServedAccount: hold.Account,
			ServedPeer:    hold.Peer,
		})
	}
	return out
}
