package proxy

import (
	"cmp"

	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// The daemon that chooses an account for a chat writes the choice into the chat's
// record (session.Chosen): only it knows why, and where the chat was. `sr status
// <chat>` asks every daemon and takes the newest (chat_view.go).

// said is what a turn's ranking says of its choice, for the record.
type said struct {
	account, why string // what spoke for that account
	left         string // why the session leaves the one before
}

// speaksFor notes what spoke for the account that a ranking chose, and leaves why
// the turn's session leaves the one before. The first to say the latter saw it. A
// turn that places nothing has no placement, and keeps neither.
func (p *turnPlacement) speaksFor(account, why string) {
	if p != nil {
		p.active.mu.Lock()
		p.said.account, p.said.why = account, why
		p.active.mu.Unlock()
	}
}

func (p *turnPlacement) leaves(left string) {
	if p != nil {
		p.active.mu.Lock()
		p.said.left = cmp.Or(p.said.left, left)
		p.active.mu.Unlock()
	}
}

// leaves is for a turn whose session has to leave the peer's account that it was
// on: it is placed anew, over every pool.
func (t *remotePoolTurn) leaves(why string) {
	t.mu.Lock()
	t.forcedSwitch = true
	t.mu.Unlock()
	t.placement.leaves(leftWords[why])
}

const (
	leftIdle     = "the chat had been idle for longer than a chat stays warm"
	leftForFable = "fable_is_back"
)

// leftWords says why a chat left its account, by the reason that the log gives: an
// accountMoveReason, an accountSwitch's, or the holder's own.
var leftWords = map[string]string{
	string(accountMoveForced):     "the client asked for another",
	string(accountMovePlacement):  leftIdle,
	string(accountMoveRetention):  "it had too little left",
	string(accountMoveExhausted):  "it had nothing left",
	string(accountMoveCapacity):   "the provider had no room there",
	string(accountMoveUsageLimit): "it was at its limit",
	string(accountMoveCredential): "its login was refused",
	string(accountMoveModel):      "it does not serve the model",
	string(accountMoveMainModel):  "the chat went on with another model",
	selectacct.VerdictHoldout:     "its owner keeps what is left",
	targetRefusedAuthInvalid:      "its login was refused",
	targetRefusedModelUnsupported: "it does not serve the model",
	"capacity_evicted":            "the provider had no room there",
	"pool_exhausted":              "it had nothing left",
	"peer_declined":               "its box had nothing left",
	leftForFable:                  "another account has Fable again",
	relay.LeftSilent:              "its box did not answer",
	relay.ReasonNoAccount:         "its box had nothing left",
	relay.ReasonAccountLimit:      "it was at its limit",
	relay.ReasonRefused:           "the provider refused a turn there",
	relay.ReasonLoginRefused:      "its login was refused",
	relay.ReasonLoginUnusable:     "its login did not work",
}

// chose records that a session goes to an account of the peer, or of this daemon
// (""). reason is a failover's, whose next account had nothing said for it. With
// none, a turn that ranked nothing goes on where it is.
func (s Server) chose(agentType, sessionID, account, peer, reason string) {
	words, ranked := s.ActiveSessions.saidOf(session.ScopedSessionKey(agentType, sessionID))
	if s.Sessions == nil || account == "" || !ranked && reason == "" {
		return
	}
	to := session.Chosen{Place: session.Place{Account: account, On: peer}}
	if to.Left = cmp.Or(leftWords[reason], words.left); words.account == account {
		to.Why = words.why
	}
	if reason == string(accountMoveForced) {
		to.Why = "the client asked for it"
	}
	s.noteChosen(agentType, sessionID, to)
}

// noteChosen writes a choice into the chat's record. It decides nothing, so a store
// that cannot be written fails no turn over it.
func (s Server) noteChosen(agentType, sessionID string, to session.Chosen) {
	if err := s.Sessions.Choose(agentType, sessionID, to); err != nil && s.Logger != nil {
		s.Logger.Warn("where a session went was not saved", "agent", agentType, "session", sessionID, "error", err)
	}
}

// saidOf is what the turn in flight that places a session says of its choice.
func (a *ActiveSessions) saidOf(key string) (words said, ranked bool) {
	if a == nil {
		return words, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for p := range a.placed {
		if p.key == key && !p.done {
			return p.said, true
		}
	}
	return words, false
}
