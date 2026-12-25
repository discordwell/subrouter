package proxy

import (
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// The other half of what kept Opus and Fable apart until 2026-12-22 (PATCHES §118).
// The rule, the owner's words and how it would stand in the budget model are in
// selectacct/fable_week_hold.go. A new Opus chat was kept off an account at its
// Fable line, and a warm one left it, once: to an account that could take the turn
// and was not at its line, here or on a peer, and nowhere when there was none.
//
// Nothing calls this file since. The owner said on 2026-12-23 that a chat in use
// stays on its account, so if Fable is kept apart again a warm chat would not leave
// for it, and this file goes.

// leavesHeldAccount reports whether a warm Opus or Sonnet turn on account, one of
// this daemon's own, left it.
func (s Server) leavesHeldAccount(r *http.Request, poolModel string, account accounts.Account, turn *remotePoolTurn) bool {
	scheduler := s.selectionScheduler(poolModel, "")
	score, _ := scheduler.KnownScore(accounts.ProviderClaude, account.ID)
	return heldForFable(poolModel) && score.FableHeld(time.Now()) && s.anotherAccountTakesWithoutHold(r, scheduler, poolModel, turn, nil, account.ID)
}

// heldForFable reports a turn that the line bound: Opus and Sonnet, and not Haiku,
// which is often the first request of a chat that will run Fable.
func heldForFable(poolModel string) bool {
	key := selectacct.ModelKey(poolModel)
	return key == selectacct.ModelKey(agentclaude.OpusFeature) || key == selectacct.ModelKey(agentclaude.SonnetFeature)
}

// leavesHeldPeerAccount is the same for a session held on a peer's account, on the
// peer's cached verdict.
func (s Server) leavesHeldPeerAccount(r *http.Request, provider accounts.Provider, poolModel string, p *RemotePool, snapshot AdminSnapshot, target string, turn *remotePoolTurn) bool {
	return provider == accounts.ProviderClaude && heldForFable(poolModel) && p.cachedFableHeld(snapshot, poolModel, target) &&
		s.anotherAccountTakesWithoutHold(r, s.selectionScheduler(poolModel, ""), poolModel, turn, p, target)
}

// cachedFableHeld reads a held account's fable_held off the peer's cached
// usage body, trusted for as long as cachedHoldVerdict trusts it, from the
// block decisionCandidates ranks the turn on: the pool entry for the turn's
// pool when the peer publishes one, else the account's top level.
func (p *RemotePool) cachedFableHeld(snapshot AdminSnapshot, poolModel, account string) bool {
	if len(snapshot.Body) == 0 || snapshot.At.IsZero() || time.Since(snapshot.At) > remotePoolHoldVerdictMaxAge {
		return false
	}
	rows, err := p.decoded.rows(snapshot.Body)
	if err != nil {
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
// own verdict is eligible and not fable_held. held is nil for an account of this
// daemon's own.
func (s Server) anotherAccountTakesWithoutHold(r *http.Request, scheduler selectacct.Scheduler, poolModel string, turn *remotePoolTurn, held *RemotePool, heldAccount string) bool {
	var local []accounts.Account
	for _, account := range filterAccountsForProvider(s.accountListContext(r.Context()), accounts.ProviderClaude) {
		if account.AuthMode == accounts.AuthModeOAuth && !selectionRefusesAccount(accounts.ProviderClaude, scheduler, account) {
			local = append(local, account)
		}
	}
	if explained, err := scheduler.Explain(SchedulerAccounts(local)); err == nil {
		for _, entry := range explained {
			if entry.Usable && !entry.Score.FableHeld(time.Now()) && (held != nil || entry.Account.ID != heldAccount) {
				return true
			}
		}
	}
	ranking := s.newCrossPoolRanking(r, accounts.ProviderClaude, poolModel, turn)
	ranking.targetedPeersOnly()
	peers, _, _ := ranking.peerCandidates()
	now := time.Now()
	for _, candidate := range peers {
		if candidate.Peer == held && candidate.Account == heldAccount {
			continue
		}
		if !candidate.Score.FableHeld(now) {
			return true
		}
	}
	return false
}
