package proxy

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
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
// cache at least an hour old (PATCHES §67).
func warmSessionIdleTTL() time.Duration { return config.InForce().ChatStaysWarm.Duration }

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
	if uptime, ok := s.ActiveSessions.Uptime(); ok && uptime >= warmSessionIdleTTL() {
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
	return !known || idle < warmSessionIdleTTL()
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

// A stay is what becomes of a chat that has an account, as far as that needs no ranking.
type stay int

const (
	chatStays stay = iota
	// chatLeaves: its account cannot serve it, or keeps shedding its model.
	chatLeaves
	// chatIsCold: nothing of it is cached, so it goes where a new chat would.
	chatIsCold
)

// cachesChats is the providers whose accounts are known to keep a chat's prompt cache for
// an hour. Trouble that passes moves none of their chats for good (owner rule P8, which the
// owner extended to Codex on 2026-09-28), and a chat whose cache is gone goes where a new
// one would (P9). Any other provider's stay where they are until the account cannot serve,
// and move with a failover.
var cachesChats = map[accounts.Provider]bool{accounts.ProviderCodex: true, accounts.ProviderClaude: true}

// stayOf is the warm-session rule (PATCHES sections 20 and 21): a WARM session keeps its
// account unless that is EVICTED -- a spent window or the owner's holdout
// (Scheduler.Evicted) -- or, for Codex, CAPACITY-EVICTING (PATCHES section 27). Nothing
// softer -- a burn projection, a ranking, a single transient error -- moves it. A chat that
// lives on a box is only lent here for a turn, and uses up no reset for that.
//
// Capacity eviction is upstream's rule, taken as written on the owner's 2026-09-28
// decision: an account that answered "model at capacity" for the request's (model, service
// tier) pool CapacityStickyEvictFailures (2) times in a row, with the mark still live,
// releases even an active or warm session. It still moves only when
// keepCapacityEvictedSession finds an account that is not shedding the pool.
//
// The shared keyless codex:fallback bucket is no conversation, so it is never warm: only a
// turn in flight keeps it, and between turns its account must be able to take a chat.
func (s Server) stayOf(agentType, sessionID string, account accounts.Account, scheduler selectacct.Scheduler) stay {
	at, keyless := schedulerAccountProvider(account.Provider), sharedCodexFallbackBucket(agentType, sessionID)
	switch {
	case scheduler.Evicted(at, account.ID),
		scheduler.Exhausted(at, account.ID) && s.remotePoolDelegated(agentType, sessionID),
		scheduler.CapacityEvicting(at, account.ID):
		return chatLeaves
	case keyless && s.activeSession(agentType, sessionID), !keyless && s.sessionWarm(agentType, sessionID),
		account.AuthMode != accounts.AuthModeOAuth, !cachesChats[accountProviderOrCodex(account)]:
		return chatStays
	}
	if idle, known := s.sessionIdle(agentType, sessionID); known && idle >= warmSessionIdleTTL() {
		return chatIsCold
	}
	if scheduler.UsableForStickySession(at, account.ID) {
		return chatStays
	}
	return chatLeaves
}

// chatLeavesForLess is leavesForLess for a chat that lives on an account here.
func (s Server) chatLeavesForLess(r *http.Request, provider accounts.Provider, agentType, sessionID, model string) bool {
	if s.Sessions == nil {
		return false
	}
	chat, known := s.Sessions.Get(agentType, sessionID)
	if _, elsewhere := s.livesOn(agentType, sessionID); !known || elsewhere {
		return false
	}
	account, here := findAccount(s.mayServe(r.Context(), provider), chat.AccountID)
	return here && s.leavesForLess(r, account, agentType, sessionID, model)
}

func (s Server) activeSession(agentType, sessionID string) bool {
	return s.ActiveSessions != nil && s.ActiveSessions.Active(agentType, sessionID)
}

// transientFailoverKeepsPin is the pin decision after a failover served the
// turn, for both layers that commit one (usageLimitRetryTransport.
// commitSuccessfulFailover and codexOverloadFailoverTransport): the session
// keeps its account when it left it for a TRANSIENT reason and has its cache there
// (cachesChats). A move already under way (pendingCommit: selection or the
// refresh left a spent pin) commits whatever the reason: that session was
// leaving its old account anyway (PATCHES §31, §35).
func transientFailoverKeepsPin(provider accounts.Provider, pendingCommit bool, leave accountSwitch) bool {
	return !pendingCommit && leave.Kind == switchTransient &&
		cachesChats[accountProviderOrCodex(accounts.Account{Provider: provider})]
}

// logTransientFailoverKept is the one line a kept pin logs, whichever layer
// kept it, so counting it per session counts every kept pin.
func logTransientFailoverKept(logger *slog.Logger, agent, session, account, servedAccount string, leave accountSwitch) {
	if logger == nil {
		return
	}
	logger.Info("transient failover served this turn; the session keeps its account",
		"agent", agent, "session", session, "account", account,
		"served_account", servedAccount, "reason", leave.Reason)
}
