package proxy

import (
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

type accountMoveReason string

const (
	accountMoveForced     accountMoveReason = "forced"
	accountMovePlacement  accountMoveReason = "placement"
	accountMoveRetention  accountMoveReason = "retention"
	accountMoveExhausted  accountMoveReason = "exhausted"
	accountMoveCapacity   accountMoveReason = "capacity"
	accountMoveUsageLimit accountMoveReason = "usage_limit"
	accountMoveCredential accountMoveReason = "credential"
	accountMoveModel      accountMoveReason = "model_incompatible"
	accountMoveOverload   accountMoveReason = "overload"
	accountMoveMainModel  accountMoveReason = "main_model_changed"
	accountMoveFableHeld  accountMoveReason = "fable_held"
)

// logAccountMove records why a session left the account holding its upstream
// prompt cache and whether persistence is deferred until the replacement
// response succeeds. scheduler is nil when the caller forced the account.
func (s Server) logAccountMove(agentType, sessionID, model, fromAccountID, toAccountID string, provider accounts.Provider, reason accountMoveReason, scheduler *selectacct.Scheduler, deferred bool) {
	if s.Logger == nil || fromAccountID == "" || fromAccountID == toAccountID {
		return
	}
	fields := []any{
		"agent", agentType,
		"session", sessionID,
		"model", model,
		"from_account", fromAccountID,
		"to_account", toAccountID,
		"move_reason", reason,
		"deferred_commit", deferred,
	}
	if scheduler == nil {
		fields = append(fields, "forced", true)
	} else {
		fields = append(fields,
			"from_exhausted", scheduler.Exhausted(schedulerAccountProvider(provider), fromAccountID),
			"from_evicted", scheduler.Evicted(schedulerAccountProvider(provider), fromAccountID),
			"from_in_holdout", scheduler.InHoldout(schedulerAccountProvider(provider), fromAccountID),
		)
	}
	s.Logger.Warn("session moved to another account; upstream prompt cache is cold", fields...)
}

func (s Server) logStickyReuse(agentType, sessionID string, account accounts.Account, scheduler selectacct.Scheduler) {
	if s.Logger == nil || accountProviderOrCodex(account) != accounts.ProviderCodex || account.AuthMode != accounts.AuthModeOAuth {
		return
	}
	if scheduler.UsableForNewSession(schedulerAccountProvider(account.Provider), account.ID) || scheduler.Exhausted(schedulerAccountProvider(account.Provider), account.ID) || !s.activeSession(agentType, sessionID) {
		return
	}
	s.Logger.Info("keeping active sticky session on constrained account",
		"agent", agentType,
		"session", sessionID,
		"account", account.ID,
		"usable_for_new_session", false,
		"exhausted", false,
	)
}

// warmSessionIdleTTL is how long a session must go untouched before it may be
// moved to a different account. The owner's rule (PATCHES §20, §21) holds for
// BOTH providers: a warm session -- a turn in flight, its last turn inside this
// window, or unseen since a restart this recent -- keeps its account until it
// is forced off (a spent 5h or weekly window, the holdout). Nothing softer (a
// burn projection, a ranking, a side request, a transient error) moves it.
//
// The window is sized for Claude's prompt cache. On a Claude subscription, Claude Code requests the one-hour prompt-cache TTL
// automatically, and every cache hit resets that timer -- so a session in use
// never goes cold and only a genuinely dormant one does. Caches are isolated
// between organisations and each pool account is its own organisation, so a
// migration is always a total cache miss rather than a partial one. It is the
// hour itself, with no margin: this idle clock starts when a turn ends and the
// cache's clock at that turn's cache read, so a session idle an hour here has a
// cache at least an hour old (PATCHES §67). A stranded chat gives up after the
// same length (DefaultStrandedGiveUp), counted from its last answered turn:
// its held attempts restart this clock.
const warmSessionIdleTTL = session.WarmSessionWindow

// sessionIdle reports how long a session (either provider) has gone without a
// locally served turn. known=false means there is no evidence either way, which
// callers must read as possibly-warm.
func (s Server) sessionIdle(agentType, sessionID string) (time.Duration, bool) {
	idle, seen := s.ActiveSessions.IdleSince(agentType, sessionID)
	if seen {
		return idle, true
	}
	// This process has observed no turn: lastSeen is in-memory and a restart
	// wipes it. The assignment's UpdatedAt is NOT a substitute -- it is when
	// the session was last ASSIGNED, not last used, so a session placed 48h
	// ago and busy every minute read as 48h idle after every deploy, and the
	// owner's rule (a warm session moves only on eviction) was broken for
	// every live conversation at once.
	//
	// What IS known: any turn since this process started would have been
	// seen. Once the process has run for a full idle bound, an unseen session
	// is genuinely idle at least that long. Before that, it may have taken a
	// turn just before the restart, so it reads as possibly-warm. Misreading
	// a cold session as warm only keeps it where it is; misreading a warm one
	// as cold throws away its cache.
	if uptime, ok := s.ActiveSessions.Uptime(); ok && uptime >= warmSessionIdleTTL {
		return uptime, true
	}
	return 0, false
}

// sessionWarm reports whether a session (either provider) is still warm on its
// account: a turn in flight, a turn inside warmSessionIdleTTL, or no evidence
// at all.
func (s Server) sessionWarm(agentType, sessionID string) bool {
	if s.activeSession(agentType, sessionID) {
		return true
	}
	idle, known := s.sessionIdle(agentType, sessionID)
	return !known || idle < warmSessionIdleTTL
}

// sharedCodexFallbackBucket reports the one sticky key every keyless Codex
// request shares: session.StickySessionID collapses each client's
// `fallback:<hash>` into codex:fallback (it keeps the identity calls -- wham,
// plugins -- on one account). That bucket is not a conversation, so one
// client's keyless turn must not make every other client's keyless turn warm:
// it would glue the bucket to a burn-refused account and hide it from the peer
// comparator. Claude does not collapse its fallback keys -- each is one
// client's session -- and they stay under the warm rule.
func sharedCodexFallbackBucket(agentType, sessionID string) bool {
	return session.ScopedSessionKey(agentType, sessionID) == "codex:fallback"
}

func (s Server) touchSessionBestEffort(agentType, sessionID string) {
	if s.Sessions == nil {
		return
	}
	if _, _, err := s.Sessions.Touch(agentType, sessionID); err != nil && s.Logger != nil {
		s.Logger.Warn("session activity update failed; continuing with sticky assignment",
			"agent", agentType,
			"session", sessionID,
			"error", err,
		)
	}
}

// reuseStickyAssignmentAcross is the warm-session rule (PATCHES sections 20 and 21):
// a WARM session, of either provider, keeps its account unless that account is
// EVICTED -- a spent window or the owner's holdout (Scheduler.Evicted) -- or,
// for Codex, CAPACITY-EVICTING (PATCHES section 27). The warm check runs before
// anything provider-specific, so no retention gate below ever sees a warm
// session. What happens to a COLD one is the provider's row of
// providerSelectionPolicies (selection_policy.go).
//
// Capacity eviction is upstream's rule, taken as written on the owner's
// 2026-09-28 decision: an account that answered "model at capacity" for the
// request's (model, service tier) pool CapacityStickyEvictFailures (2) times in
// a row, with the mark still live, releases even an active or warm session.
// One failure never does -- the mark only ranks -- and the account's first
// success resets the count. A released session still moves only when
// keepCapacityEvictedSession finds an account that is not shedding the pool
// and can hold the session; otherwise it stays, cache intact. Marks exist only
// for Codex and only with the overload failover on, so Claude, and Codex with
// the failover off, see exactly the warm rule above.
//
// Only a COLD session reaches the softer checks. A cold OAuth session of
// either provider -- idle past warmSessionIdleTTL, or a delegated one whose
// peer hold lapsed on that same bound -- re-ranks across every pool
// (migrateIdleSessionAcross, owner rule P9). The shared keyless
// codex:fallback bucket, which is never warm but rarely stale, reads
// UsableForStickySession between turns: the same eligibility predicate as a
// new session, on the MEASURED score, so live debits between refreshes cannot
// push a 30%-headroom account under the floor and move it (upstream 1a1fcee).
//
// ranking is the turn's cross-pool ranking, so a cold session its provider
// re-ranks is ranked against every peer account too (P9). It decides only
// WHETHER the session leaves; the per-provider cold rules are the
// providerSelectionPolicy table (selection_policy.go).
func (s Server) reuseStickyAssignmentAcross(agentType, sessionID string, account accounts.Account, scheduler selectacct.Scheduler, availableAccounts []accounts.Account, ranking *crossPoolRanking) bool {
	// What evicts a warm session: its account spent a window or reached the
	// owner's holdout. Nothing softer -- a burn projection, a ranking, a
	// single transient error -- moves it. A chat that lives on a box is only lent
	// here for a turn, and uses up no reset for that.
	at := schedulerAccountProvider(account.Provider)
	if scheduler.Evicted(at, account.ID) || scheduler.Exhausted(at, account.ID) && s.remotePoolDelegated(agentType, sessionID) {
		return false
	}
	// The one owner-approved exception (PATCHES section 27): the account keeps
	// shedding this model's requests -- two consecutive capacity failures in
	// the request's pool, mark still live. Release the session so selection
	// can move it if the pool has an account that is not shedding
	// (keepCapacityEvictedSession keeps it otherwise). Upstream's position:
	// after the hard gate, before activity, so it applies to warm and active
	// sessions alike. Inert without marks (no failover, no failures, Claude).
	if scheduler.CapacityEvicting(schedulerAccountProvider(account.Provider), account.ID) {
		return false
	}
	// The Fable week hold (PATCHES §118) releases a warm Opus or Sonnet
	// session from an account at or under its Fable line, as capacity
	// eviction does: the ranking then moves it once, to an account that can
	// take the turn and is not held, and keeps it here when there is none.
	if scheduler.FableHeld(schedulerAccountProvider(account.Provider), account.ID) {
		return false
	}
	// Warm keeps its account, for both providers. Codex used to skip this and
	// re-pick on the 5h burn projection between turns: measured 2026-09-17..24,
	// 3,700 moves in 39,404 calls for one user, a median 15 s after the
	// previous call and 1,806 of them straight back.
	if sharedCodexFallbackBucket(agentType, sessionID) {
		// Not a conversation, so never warm: the pre-merge cold Codex rule, where
		// only a turn in flight keeps the account.
		if s.activeSession(agentType, sessionID) {
			return true
		}
	} else if s.sessionWarm(agentType, sessionID) {
		return true
	}
	if account.AuthMode != accounts.AuthModeOAuth {
		return true
	}
	policy := selectionPolicyFor(account)
	// A STALE session -- idle a full warmSessionIdleTTL, so its upstream cache
	// is gone -- re-ranks across every pool (owner rule P9), for every provider
	// whose row says coldRerank. The ranking alone decides: a stale session on
	// an account that still passes the retention floor moves when another local
	// account or a peer account outranks it, and one below the floor stays when
	// nothing does (placeAcrossPools already demotes it). Past the warm check a
	// conversation key is always stale (sessionWarm reads unknown as warm); the
	// one key that reaches here WITHOUT being stale is Codex's shared keyless
	// bucket, which is never warm and so falls through to the retention floor.
	if policy.coldRerank {
		if idle, known := s.sessionIdle(agentType, sessionID); known && idle >= warmSessionIdleTTL {
			return !s.migrateIdleSessionAcross(agentType, sessionID, account, scheduler, availableAccounts, ranking)
		}
	}
	if policy.retentionFloorGated {
		// Not stale (the keyless bucket between turns): the account must still
		// take a new session, judged on the measured score (T1) rather than the
		// live-debited one, so live debits between refreshes cannot push a
		// healthy account under the floor and move the bucket off it. Never
		// reached by a warm session: the owner's rule above wins.
		return scheduler.UsableForStickySession(schedulerAccountProvider(account.Provider), account.ID)
	}
	return true
}

// migrateIdleSessionAcross decides whether a dormant session should be re-picked
// (reuseStickyAssignmentAcross calls it for stale OAuth sessions of both providers). Pick already ranks by weekly pace, local preference, the weekly
// reserve and session spread, but it only runs for sessions with no assignment:
// a bound session keeps its account until that account is fully exhausted, so a
// long-lived session sits wherever it happened to land on its first turn and
// ignores every signal the ranking exists to express.
//
// Past the idle TTL the binding protects nothing, so the session simply
// re-ranks: whatever Pick names now is where it goes.
//
// This used to be one-directional -- movement only ever toward an account
// inside its weekly roll window -- on the theory that moving between two steady
// accounts was churn worth avoiding. Both halves of that were wrong. The cache
// is already gone by this point, so a move costs nothing to be wrong about; and
// the two rules stranded sessions in the states the ranking most wants to
// unwind. Requiring the DESTINATION to be draining pinned idle sessions onto an
// account already at its endgame concurrency cap, since the comparator demotes a
// capped account below every routable one and the better destination is a steady
// account by definition -- the taper could shed load onto new sessions but never
// off the sessions already sitting there. Refusing to leave a draining SOURCE
// blocked the move from an account rolling in a day to one rolling in an hour,
// which is the ordering the comparator states outright.
//
// Oscillation is bounded by construction rather than by the direction rule: a
// session re-ranks only after another full idle TTL, and rankBucket quantizes
// near-ties so two comparable accounts do not trade sessions on noise.
//
// It is the ONE cross-pool ranking (PATCHES §31 D7, owner rule P9): with the
// turn's ranking it weighs every eligible peer account alongside the local
// ones, so a cold session whose own account is still the best LOCAL one moves
// to a peer account that outranks it -- the gap where the sticky path returned
// a zero capacity and the peer comparison read the cold session as warm.
func (s Server) migrateIdleSessionAcross(agentType, sessionID string, account accounts.Account, scheduler selectacct.Scheduler, availableAccounts []accounts.Account, ranking *crossPoolRanking) bool {
	idle, known := s.sessionIdle(agentType, sessionID)
	if !known || idle < warmSessionIdleTTL {
		return false
	}
	placement, err := s.placeForSession(scheduler, availableAccounts, ranking, nil, "cold")
	if err != nil {
		return false
	}
	if placement.Account.ID == account.ID {
		// The session's own account is still the best LOCAL one, so locally it
		// stays -- the turn origin/main never compared with the peer at all
		// (the P9 gap). A peer account with a verdict may take it now; a peer
		// nobody has read, free to place it past a burndown cap, may not
		// (targetedOnly). The best local account does not depend on the peers,
		// so this is decided before the answer is used.
		ranking.targetedPeersOnly()
		if placement.Peer != nil && placement.Peer.Account == "" {
			if placement, err = s.placeForSession(scheduler, availableAccounts, ranking, nil, "cold"); err != nil {
				return false
			}
		}
	}
	if !placement.Local && placement.Peer != nil {
		if s.Logger != nil {
			s.Logger.Info("re-ranking idle session",
				"agent", agentType,
				"provider", accountProviderOrCodex(account),
				"session", sessionID,
				"from_account", account.ID,
				"to_peer", placement.Peer.Peer.name(),
				"to_account", placement.Peer.Account,
				"idle_seconds", int64(idle.Seconds()),
				"idle_threshold_seconds", int64(warmSessionIdleTTL.Seconds()),
			)
		}
		return true
	}
	best := placement.Account
	if best.ID == account.ID {
		return false
	}
	// A re-rank is a placement: it never moves a session INTO an account whose
	// credential store is not answering (placeableAccounts). It never moves one
	// OFF such an account either -- the session keeps it, as through any other
	// trouble that has not reached a verdict.
	if destination, ok := findAccount(availableAccounts, best.ID); ok && credentialStoreNotAnswering(destination) {
		return false
	}
	// Pick ranks routable accounts above unusable ones and the account this
	// session already holds is one of the candidates, so the winner is never
	// worse-tiered than where it sits today. That leaves one case worth
	// refusing: a pool where everything is spent, where the move buys nothing.
	// A closed winner is refused the same way: the session would arrive there
	// as a new one, and a closed queue takes none.
	if scheduler.Evicted(schedulerAccountProvider(best.Provider), best.ID) ||
		scheduler.QueueClosed(schedulerAccountProvider(best.Provider), best.ID) ||
		scheduler.PinOnly(schedulerAccountProvider(best.Provider), best.ID) {
		return false
	}
	if s.Logger != nil {
		s.Logger.Info("re-ranking idle session",
			"agent", agentType,
			"provider", accountProviderOrCodex(account),
			"session", sessionID,
			"from_account", account.ID,
			"to_account", best.ID,
			"idle_seconds", int64(idle.Seconds()),
			"idle_threshold_seconds", int64(warmSessionIdleTTL.Seconds()),
		)
	}
	return true
}

func (s Server) activeSession(agentType, sessionID string) bool {
	return s.ActiveSessions != nil && s.ActiveSessions.Active(agentType, sessionID)
}
