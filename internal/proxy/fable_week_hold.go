package proxy

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// The Fable week hold at selection (PATCHES §118; the rule is
// selectacct/fable_week_hold.go). An Opus or Sonnet turn ranks an account at
// or under its Fable line below every account that can take the turn and is
// not, so a new session is kept off it. A warm session there is released, as
// capacity eviction releases one, and moves once: to an account that can take
// the turn and is not held, local or on a peer, and nowhere when there is
// none. A session held on a peer's account moves the same way, on the peer's
// cached verdict (leavesHeldPeerAccount).

// sessionStateFableHeld is the decision line's session_state for a session
// released from an account held for Fable.
const sessionStateFableHeld = "fable_held"

const (
	fableHeldLeaveMessage   = "claude session leaving an account held for fable"
	fableHeldStayMessage    = "claude session stays on an account held for fable; every account that can take the turn is held"
	fableHoldKeptOffMessage = "claude new session kept off an account held for fable"
)

// logFableHeldLeave records where the ranking sends a session released from
// an account held for Fable: Info when it moves, Debug when it stays because
// every account that can take the turn is held too.
func (s Server) logFableHeldLeave(agentType, sessionID, model string, from accounts.Account, placement crossPoolPlacement) {
	if s.Logger == nil {
		return
	}
	fields := []any{"agent", agentType, "session", sessionID, "model", model, "account", from.ID}
	switch {
	case !placement.Local && placement.Peer != nil:
		s.Logger.Info(fableHeldLeaveMessage, append(fields, "to_peer", placement.Peer.Peer.name(), "to_account", placement.Peer.Account)...)
	case placement.Account.ID != from.ID:
		s.Logger.Info(fableHeldLeaveMessage, append(fields, "to_account", placement.Account.ID)...)
	default:
		s.Logger.Debug(fableHeldStayMessage, fields...)
	}
}

// logFableHoldKeptOff records a new session the hold kept off the account the
// ranking would otherwise have chosen.
func (s Server) logFableHoldKeptOff(agentType, sessionID, model string, placement crossPoolPlacement) {
	if s.Logger == nil || placement.KeptOff == "" {
		return
	}
	fields := []any{"agent", agentType, "session", sessionID, "model", model, "kept_off", placement.KeptOff}
	if !placement.Local && placement.Peer != nil {
		fields = append(fields, "to_peer", placement.Peer.Peer.name(), "to_account", placement.Peer.Account)
	} else {
		fields = append(fields, "to_account", placement.Account.ID)
	}
	s.Logger.Info(fableHoldKeptOffMessage, fields...)
}

// leavesHeldPeerAccount is serveHeldTurn's §118 step for a session held on a
// peer's account: an Opus or Sonnet turn leaves it when the peer's cached
// verdict says the account is held for Fable and another account can take
// the turn without the hold. Otherwise the hold stays, and the turn goes to
// the held account.
func (s Server) leavesHeldPeerAccount(r *http.Request, provider accounts.Provider, poolModel string, p *RemotePool, snapshot AdminSnapshot, target string, turn *remotePoolTurn) bool {
	if provider != accounts.ProviderClaude {
		return false
	}
	scheduler := s.selectionScheduler(poolModel, "")
	if !scheduler.HoldsForFable() || !p.cachedFableHeld(snapshot, poolModel, target) {
		return false
	}
	return s.anotherAccountTakesWithoutHold(r, scheduler, poolModel, turn, p, target)
}

// cachedFableHeld reads a held account's fable_held off the peer's cached
// usage body, trusted for as long as cachedHoldVerdict trusts it, from the
// block decisionCandidates ranks the turn on: the pool entry for the turn's
// pool when the peer publishes one, else the account's top level.
func (p *RemotePool) cachedFableHeld(snapshot AdminSnapshot, poolModel, account string) bool {
	if len(snapshot.Body) == 0 || snapshot.At.IsZero() || time.Since(snapshot.At) > remotePoolHoldVerdictMaxAge {
		return false
	}
	var rows []remotePoolAccountUsage
	if json.Unmarshal(snapshot.Body, &rows) != nil {
		return false
	}
	poolKey := selectacct.ModelKey(poolModel)
	for _, row := range rows {
		if row.Provider != string(accounts.ProviderClaude) || row.ID != account || row.unmeasured() || row.knownInvalid() {
			continue
		}
		normalized := row.Normalized
		if pool, ok := row.Normalized.Pools[poolKey]; ok && poolKey != "" {
			normalized = inheritPeerAccountFacts(pool, row.Normalized)
		}
		return normalized.NewSession != nil && normalized.NewSession.FableHeld
	}
	return false
}

// anotherAccountTakesWithoutHold reports whether an account other than the
// held one can take this turn and is not held for Fable: a local account the
// turn's scheduler finds routable for a new session, or a peer account whose
// own verdict is eligible and not fable_held. A peer without verdicts says
// nothing about its accounts' lines and is not counted.
func (s Server) anotherAccountTakesWithoutHold(r *http.Request, scheduler selectacct.Scheduler, poolModel string, turn *remotePoolTurn, held *RemotePool, heldAccount string) bool {
	var local []accounts.Account
	for _, account := range filterAccountsForProvider(s.accountListContext(r.Context()), accounts.ProviderClaude) {
		if account.AuthMode == accounts.AuthModeOAuth && !selectionRefusesAccount(accounts.ProviderClaude, scheduler, account) {
			local = append(local, account)
		}
	}
	if explained, err := scheduler.Explain(SchedulerAccounts(local)); err == nil {
		for _, entry := range explained {
			if entry.Usable && !scheduler.FableHeld(entry.Account.Provider, entry.Account.ID) {
				return true
			}
		}
	}
	ranking := s.newCrossPoolRanking(r, accounts.ProviderClaude, poolModel, turn)
	ranking.targetedPeersOnly()
	peers, _, _ := ranking.peerCandidates()
	now := time.Now()
	for _, candidate := range peers {
		if (candidate.Peer == held && candidate.Account == heldAccount) || candidate.Legacy {
			continue
		}
		if !candidate.Score.FableHeld(now) {
			return true
		}
	}
	return false
}
