package proxy

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// refreshSelectedAccount refreshes the account selection chose and, only when
// that credential is proven dead, fails over to another one. The bool reports
// a failover: the replacement is provisional, and the caller commits the
// session to it only once it answers 2xx.
//
// Order matters, and it is the one thing a merge of this function must keep:
//
//  1. A refresh that reached NO verdict (refreshFailureIsTransient: the
//     caller's cancel, a deadline, a network error, the token endpoint's
//     429/5xx) is wrapped in errRefreshTransient and returned first. It marks
//     nothing and moves nothing; the handler serves that one turn from the
//     peer without a hold, or answers 502 with X-Subrouter-Transient
//     (PATCHES section 20). Upstream's terminal-only gate alone would return
//     these unwrapped, and the handler could no longer tell a blip from a
//     decline.
//  2. Only a verdict that the credential cannot serve fails over
//     (refreshFailureCannotServe: upstream 97599d7's terminal allowlist plus
//     the fork's missing-profile / missing-token states and Anthropic's
//     account_on_hold). An unrecognised error is surfaced rather than
//     spending a healthy account's standing.
func (s Server) refreshSelectedAccount(ctx context.Context, provider accounts.Provider, agentType, sessionID, userEmail string, r *http.Request, account accounts.Account) (accounts.Account, bool, error) {
	refreshed, err := s.refreshAccount(ctx, account)
	if err == nil {
		// A Claude control-plane call is never answered from a credential
		// recorded dead (control_plane.go). Read after the refresh, which may
		// have found a new sign-in in the store.
		if claudeControlPlaneRequest(provider, r) && session.ExtractAccountID(r) == "" && s.claudeCredentialDead()(refreshed) {
			return refreshed, false, &controlPlaneIdentityError{State: identityDead, Account: refreshed.ID}
		}
		return refreshed, false, nil
	}
	if session.ExtractAccountID(r) != "" || account.AuthMode != accounts.AuthModeOAuth {
		return account, false, err
	}
	// A refresh that never reached the account says nothing about it. Failing
	// over on one used to mark the account exhausted for DefaultExhaustedTTL
	// and rebind the session -- and, when the CLIENT had hung up, the loop below
	// re-ran every refresh on the same cancelled context, so a single Esc marked
	// the whole local pool exhausted (2,725 such marks 2026-09-10..24) and
	// pushed everything else to the peer. A warm session
	// moves only when its account is evicted; a failed round trip is not that.
	if refreshFailureIsTransient(ctx, err) {
		return account, false, fmt.Errorf("%w: %w", errRefreshTransient, err)
	}
	// A peer's target (PATCHES §31) is served by that account or refused, so a
	// refresh verdict against it never fails over to another one. Checked AFTER
	// the transient test on purpose: a blip keeps its 502 + X-Subrouter-Transient
	// answer (the decider keeps its hold), and only a verdict refuses. A
	// credential that cannot serve is marked as the failover below marks it, so
	// the published verdict stops offering it.
	if targetAccountFromRequest(r) != "" {
		return account, false, &targetRefusedError{Account: account.ID, Reason: targetRefusedAuthInvalid, cause: err}
	}
	// The Claude control plane is answered by its one identity or refused
	// (control_plane.go): a failover would answer this call as another
	// organization, and the next call would go back to the dead identity.
	// Checked after the transient test, as for a target: a blip keeps its 502
	// and the hold.
	if claudeControlPlaneRequest(provider, r) {
		return account, false, &controlPlaneIdentityError{State: identityRefreshFailed, Account: account.ID, cause: err}
	}
	// Only a credential that cannot serve justifies failing over, for every
	// managed OAuth source: otherwise an expired Kimi profile with a revoked
	// refresh token aborts before the response-level failover transport can
	// try another profile, and an unrecognised error would cost a healthy
	// account its place for the credential TTL.
	if !refreshFailureCannotServe(err) {
		return account, false, err
	}
	if s.Logger != nil {
		s.Logger.Warn("selected OAuth account refresh failed, trying another account", "provider", provider, "account", account.ID, "error", err)
	}
	tried := map[string]struct{}{account.ID: {}}
	lastErr := err
	oauthOnly := provider == accounts.ProviderCodex &&
		(codexOAuthRequiredPath(r.URL.Path) || codexModelCatalogRequest(r))
	// A week that is spent for the big models still takes Haiku (PATCHES §130).
	poolModel := ""
	if provider == accounts.ProviderClaude {
		poolModel = claudePoolModel(session.ExtractModel(r, s.MaxBodyBytes))
	}
	for {
		next, pickErr := s.retryAccount(ctx, provider, poolModel, tried, oauthOnly)
		if pickErr != nil {
			candidates := filterAccountsForProvider(s.accountListContext(ctx), provider)
			if refusal := s.poolExhaustedError(provider, candidates, poolModel); len(refusal.refused) > 0 {
				return account, false, refusal
			}
			return account, false, lastErr
		}
		tried[next.ID] = struct{}{}
		refreshed, err = s.refreshAccount(ctx, next)
		if err == nil {
			return refreshed, true, nil
		}
		if refreshFailureIsTransient(ctx, err) {
			return next, false, fmt.Errorf("%w: %w", errRefreshTransient, err)
		}
		if !refreshFailureCannotServe(err) {
			return next, false, err
		}
		lastErr = err
		if s.Logger != nil {
			s.Logger.Warn("retry OAuth account refresh failed", "provider", provider, "account", next.ID, "error", err)
		}
	}
}

// goOnWith is where a turn goes on whose account cannot serve it: the ranking a
// new session gets, over candidates of this daemon, counted on the account from
// the moment it is chosen (PATCHES §117). A spent account's warm chats all come
// at once, and each would find the next account free of the others.
func (s Server) goOnWith(ctx context.Context, scheduler selectacct.Scheduler, candidates []accounts.Account) (accounts.Account, error) {
	placement, _ := ctx.Value(turnPlacementKey{}).(*turnPlacement)
	placed, err := s.placeForSession(scheduler, candidates, nil, placement, "")
	return placed.Account, err
}

func (s Server) retryAccount(ctx context.Context, provider accounts.Provider, poolModel string, tried map[string]struct{}, oauthOnly bool) (accounts.Account, error) {
	candidates := filterAccountsForProvider(s.accountListContext(ctx), provider)
	if oauthOnly {
		candidates = oauthAccounts(candidates)
	}
	if len(candidates) == 0 {
		return accounts.Account{}, fmt.Errorf("no %s accounts available", provider)
	}
	untried := make([]accounts.Account, 0, len(candidates))
	for _, account := range candidates {
		if _, ok := tried[account.ID]; ok {
			continue
		}
		untried = append(untried, account)
	}
	// Stale quota scores are retryable for Codex, but explicit account
	// exclusions are authoritative and must never be bypassed by that policy.
	if provider == accounts.ProviderCodex && s.SchedulerRef != nil {
		eligible := untried[:0]
		for _, account := range untried {
			_, allowed := s.SchedulerRef.RunIfAccountNotExplicitlyBlocked(
				schedulerAccountProvider(account.Provider), account.ID, "", time.Now(), func() {})
			if !allowed {
				continue
			}
			eligible = append(eligible, account)
		}
		untried = eligible
	}
	if len(untried) == 0 {
		return accounts.Account{}, fmt.Errorf("no untried %s accounts available", provider)
	}
	if provider == accounts.ProviderCodex || provider == accounts.ProviderClaude {
		s.refreshUsageScoresForRequest(ctx)
	}
	scheduler := s.selectionScheduler(poolModel, "")
	untried = withoutClosedQueues(scheduler, withoutPinOnly(scheduler, untried))
	if len(untried) == 0 {
		return accounts.Account{}, fmt.Errorf("no untried %s accounts with an open admission queue", provider)
	}
	// A failover is a placement: prefer an account whose store answers, but
	// never at the price of the Evicted refusal below (placeableAccounts).
	untried = placeableAccounts(untried, func(candidate accounts.Account) bool {
		return scheduler.Evicted(schedulerAccountProvider(candidate.Provider), candidate.ID)
	})
	account, err := s.goOnWith(ctx, scheduler, untried)
	if err != nil {
		return accounts.Account{}, err
	}
	// Codex usage snapshots can be stale or unavailable after a credential
	// refresh failure. Try every untried OAuth account the owner's holdout does
	// not cover and let its refresh (or the upstream response) establish the
	// truth; explicit credential failures are still marked and excluded by the
	// caller (upstream #400). The holdout is never entered (PATCHES §20), and
	// every other provider keeps the Evicted gate.
	providerKey := schedulerAccountProvider(account.Provider)
	staleCodexExhaustion := provider == accounts.ProviderCodex && account.AuthMode == accounts.AuthModeOAuth &&
		!scheduler.InHoldout(providerKey, account.ID)
	if scheduler.Evicted(providerKey, account.ID) && !staleCodexExhaustion {
		return accounts.Account{}, s.poolExhaustedError(provider, untried, poolModel)
	}
	return account, nil
}

// rerouteModelIncompatibility picks the next failover candidate. Codex ChatGPT
// model compatibility is OAuth-only; Kimi plan/model capability applies to the
// selected account regardless of how that account's credential is represented.
func (s Server) rerouteModelIncompatibility(ctx context.Context, provider accounts.Provider, agentType, sessionID, userEmail, accountID, model string, tried map[string]struct{}) (accounts.Account, error) {
	if model != "" && s.SchedulerRef != nil {
		s.SchedulerRef.MarkModelIncompatible(provider, accountID, model)
	}
	if tried == nil {
		tried = make(map[string]struct{}, 1)
	}
	if accountID != "" {
		tried[accountID] = struct{}{}
	}
	// This runs inside the replay transport, so selection is provisional until
	// the replacement request returns 2xx. Persisting here would pin the session
	// to an account that may immediately reject or fail the replay.
	account, err := s.oauthRetryCandidate(ctx, provider, agentType, sessionID, userEmail, model, tried, provider == accounts.ProviderCodex, false)
	if err != nil && s.Logger != nil {
		s.Logger.Warn("model incompatibility has no alternate account",
			"provider", provider,
			"agent", agentType,
			"session", sessionID,
			"account", accountID,
			"model", model,
			"error", err)
	}
	return account, err
}

func (s Server) rerouteModelIncompatibilityForReconnect(ctx context.Context, provider accounts.Provider, agentType, sessionID, userEmail, accountID, model string) error {
	next, err := s.rerouteModelIncompatibility(ctx, provider, agentType, sessionID, userEmail, accountID, model, nil)
	if err != nil {
		return err
	}
	_, err = s.commitSessionReassignment(agentType, sessionID, accountID, next.ID, userEmail)
	return err
}

// oauthRetryAccount is oauthRetryCandidate plus an immediate sticky commit, for
// the one caller with no later success boundary of its own to commit at: the
// websocket quota reconnect (the next connection must land on the new account).
// The HTTP retry transport and the Opus substitution stage use
// oauthRetryCandidate and commit once the new account has answered instead.
func (s Server) oauthRetryAccount(ctx context.Context, provider accounts.Provider, agentType, sessionID, userEmail, poolModel string, tried map[string]struct{}, oauthOnly bool) (accounts.Account, error) {
	account, err := s.oauthRetryCandidate(ctx, provider, agentType, sessionID, userEmail, poolModel, tried, oauthOnly, false)
	if err != nil {
		return accounts.Account{}, err
	}
	if s.Sessions != nil {
		if _, err := s.Sessions.Put(agentType, sessionID, account.ID, userEmail); err != nil {
			return accounts.Account{}, err
		}
	}
	return account, nil
}

// oauthRetryCandidate selects and refreshes a candidate without changing the
// durable sticky assignment. In-request replay commits only after a 2xx
// response, while pre-request refresh callers return a pending-commit bit to
// their protocol-specific success boundary.
//
// Candidates exclude EVICTED OAuth accounts (spent, or inside the owner's
// holdout) -- the fork's filter, which upstream dropped in ddb8744 -- and
// accounts whose admission queue is closed, since the session arrives there
// as a new one (PATCHES §72). The HTTP
// usage failover alone takes the narrow part of ddb8744 back, after this has
// nothing left: oauthRecoveryProbeCandidate. A passing switch (switchTransient)
// passes over an account that awaits its reset too: this turn would use the reset
// up, for an account that is itself about to serve again. A forced one may take it.
// Upstream's reservation variant (#644, oauthRetryCandidateWithReservation)
// is not taken: a replacement is debited with NoteRouted when it is used, as
// selection's pick is (PATCHES §26).
func (s Server) oauthRetryCandidate(ctx context.Context, provider accounts.Provider, agentType, sessionID, userEmail, poolModel string, tried map[string]struct{}, oauthOnly, passing bool) (accounts.Account, error) {
	return s.oauthCandidate(ctx, provider, poolModel, tried, oauthOnly, false, passing)
}

// oauthOverflowCandidate is oauthRetryCandidate for one request a full
// admission queue turned away while its session keeps its pin. Like
// admissionSpill it may land on an account whose queue is closed: the session
// does not arrive there.
func (s Server) oauthOverflowCandidate(ctx context.Context, provider accounts.Provider, poolModel string, tried map[string]struct{}, oauthOnly bool) (accounts.Account, error) {
	return s.oauthCandidate(ctx, provider, poolModel, tried, oauthOnly, true, true)
}

func (s Server) oauthCandidate(ctx context.Context, provider accounts.Provider, poolModel string, tried map[string]struct{}, oauthOnly, overflow, passing bool) (accounts.Account, error) {
	allCandidates := filterAccountsForProvider(s.accountListContext(ctx), provider)
	if len(allCandidates) == 0 {
		return accounts.Account{}, fmt.Errorf("no %s accounts available", provider)
	}
	s.refreshUsageScoresForRequest(ctx)
	// Loop so a single account with a dead OAuth token (refresh returns
	// invalid_grant) does NOT abort failover: skip it and try the next untried
	// candidate. Before this, one expired refresh token in the pool made the
	// caller log "no alternate account" and return the 429 to the client even
	// though healthy accounts remained untried.
	var lastErr error
	for {
		// Capacity marks of the caller's tier (every tier when it did not
		// say): a failover replacement avoids accounts shedding the model.
		scheduler := s.withCapacityMarks(s.selectionScheduler(poolModel, ""), provider, poolModel, codexServiceTierFromContext(ctx))
		candidates := make([]accounts.Account, 0, len(allCandidates))
		for _, account := range allCandidates {
			if _, ok := tried[account.ID]; ok {
				continue
			}
			if oauthOnly && account.AuthMode != accounts.AuthModeOAuth {
				continue
			}
			if provider == accounts.ProviderClaude && s.admission != nil &&
				s.admission.paused(admissionKeyFor(schedulerAccountProvider(account.Provider), account.ID, poolModel), time.Now()) {
				// Its admission bucket is paused after a rate limit: a
				// replay there would only queue behind the pause (upstream
				// #645).
				continue
			}
			// The holdout filter (PATCHES section 20): a failover pick must not
			// walk a session into an exhausted account or the owner's reserve.
			// It is also the decline the Opus substitution reads as "no
			// capacity". Upstream dropped it (ddb8744). The "trying anyway"
			// below covers accounts under the new-session floor, not a stale
			// exhaustion zero, which never gets past this filter; the HTTP
			// usage failover probes those last (oauthRecoveryProbeCandidate).
			if at := schedulerAccountProvider(account.Provider); account.AuthMode == accounts.AuthModeOAuth &&
				(scheduler.Evicted(at, account.ID) || passing && scheduler.Exhausted(at, account.ID)) {
				continue
			}
			candidates = append(candidates, account)
		}
		if !overflow {
			candidates = withoutClosedQueues(scheduler, candidates)
		}
		// Even one overflowed request is the pool's work (§98).
		candidates = withoutPinOnly(scheduler, candidates)
		// A live controller cooldown is stronger evidence than a stale score.
		// Do not spend replay attempts on accounts the controller has
		// explicitly held out after an authoritative 429/401 (upstream #544).
		if provider == accounts.ProviderClaude && s.SchedulerRef != nil {
			now := time.Now()
			eligible := candidates[:0]
			for _, candidate := range candidates {
				candidateProvider := schedulerAccountProvider(candidate.Provider)
				if _, blocked := s.SchedulerRef.ExplicitBlockedUntilFor(candidateProvider, candidate.ID, poolModel, now); blocked {
					continue
				}
				eligible = append(eligible, candidate)
			}
			if len(eligible) == 0 && len(candidates) > 0 {
				return accounts.Account{}, fmt.Errorf("all %s retry candidates are in controller cooldown: %w", provider, s.poolExhaustedError(provider, allCandidates, poolModel))
			}
			candidates = eligible
		}
		if len(candidates) == 0 {
			if lastErr != nil {
				return accounts.Account{}, lastErr
			}
			return accounts.Account{}, fmt.Errorf("no untried non-exhausted %s accounts available: %w", provider, s.poolExhaustedError(provider, allCandidates, poolModel))
		}
		account, err := s.goOnWith(ctx, scheduler, candidates)
		if err != nil {
			return accounts.Account{}, err
		}
		if account.AuthMode == accounts.AuthModeAPIKey {
			return account, nil
		}
		// Do not stop failover when the best untried account looks exhausted: scores
		// can be stale, so trying it (the retry loop is bounded by maxAttempts and
		// the tried set) is strictly better than refusing an account that may have
		// quota. A truly exhausted account just returns the upstream's own limit.
		if !scheduler.RanksOnBudget() && !scheduler.UsableForNewSession(schedulerAccountProvider(account.Provider), account.ID) && s.Logger != nil {
			s.Logger.Warn("usage-limit retry selecting OAuth account below new-session headroom; trying anyway",
				"provider", provider,
				"account", account.ID,
				"exhausted", scheduler.Exhausted(schedulerAccountProvider(account.Provider), account.ID))
		}
		refreshed, err := s.refreshAccount(ctx, account)
		if err != nil {
			if ctx.Err() != nil {
				// The request itself was cancelled or timed out; abort failover
				// without poisoning the account's routing score.
				return accounts.Account{}, err
			}
			// Skip this account for the rest of THIS failover and try the next
			// untried candidate. Only poison the routing score for a terminal
			// credential failure (a dead/expired refresh token, invalid_grant); a
			// transient refresh failure (network blip, token-service hiccup,
			// keychain error) must not mark an otherwise-healthy account exhausted.
			tried[account.ID] = struct{}{}
			lastErr = err
			if s.Logger != nil {
				s.Logger.Warn("usage-limit retry skipping OAuth account with failed refresh",
					"provider", provider,
					"account", account.ID,
					"error", err)
			}
			continue
		}
		return refreshed, nil
	}
}

// oauthRecoveryProbeCandidate is the usage failover's last resort, asked only
// once oauthRetryCandidate has no account left and every give-up stage
// (fableFallbackResponse: the Fable chain, Opus, the peer pool) has declined
// (upstream ddb8744, narrowed; PATCHES section 44): an untried OAuth account
// that is evicted only because its measured score still reads zero after its
// authoritative exhaustion mark lapsed.
//
// Such a zero may be stale. A mark lapses at the reset the upstream named,
// but the zero it re-anchored is carried forward (Fresh=false) for as long as
// that account's usage fetches keep failing, so a recovered account used to
// stay out of failover until a fetch finally succeeded -- unbounded while the
// usage endpoint throttles. pruneExpired already grants such an account one
// optimistic probe (recoveryProbeReady), but only the tenant credential lease
// ever consumed it. SchedulerRef.BlockedUntilFor reports the allowance: an
// account with no allowance, a live mark of any kind, or its weekly budget in
// the owner's holdout is never a probe candidate, so the holdout (§20) and
// every live refusal still bind. The allowance is consumed right before the
// attempt goes out (claimRecoveryProbeCandidate); if the account is still
// spent, its 429 re-marks it with the new reset, one attempt per lapse.
//
// Nothing else asks for one: the websocket quota reconnect (oauthRetryAccount),
// rerouteModelIncompatibility, and the Opus stage, whose oauthRetryCandidate
// error is its "no capacity" decline (§11), never see a probe candidate.
func (s Server) oauthRecoveryProbeCandidate(ctx context.Context, provider accounts.Provider, poolModel string, tried map[string]struct{}) (accounts.Account, bool) {
	if s.SchedulerRef == nil {
		return accounts.Account{}, false
	}
	scheduler := s.scheduler().ForModel(poolModel).WithReserves(s.AccountReserves)
	// The identity-only account reads exactly as this probe's quarry -- evicted
	// by a zero, no live mark (withIdentityOnlyOverlay) -- so it is named out.
	for _, account := range s.withoutIdentityOnly(filterAccountsForProvider(s.accountListContext(ctx), provider)) {
		if _, ok := tried[account.ID]; ok || account.AuthMode != accounts.AuthModeOAuth {
			continue
		}
		scoreProvider := schedulerAccountProvider(account.Provider)
		if !scheduler.Exhausted(scoreProvider, account.ID) || scheduler.InHoldout(scoreProvider, account.ID) ||
			scheduler.PinOnly(scoreProvider, account.ID) {
			continue
		}
		if _, blocked := s.SchedulerRef.BlockedUntilFor(scoreProvider, account.ID, poolModel, time.Now()); blocked {
			continue
		}
		refreshed, err := s.refreshAccount(ctx, account)
		if err != nil {
			if ctx.Err() != nil {
				return accounts.Account{}, false
			}
			tried[account.ID] = struct{}{}
			if s.Logger != nil {
				s.Logger.Warn("usage-limit retry skipping recovery probe with failed refresh",
					"provider", provider, "account", account.ID, "error", err)
			}
			continue
		}
		return refreshed, true
	}
	return accounts.Account{}, false
}

// claimRecoveryProbeCandidate is the probe the usage failover sends: the first
// oauthRecoveryProbeCandidate whose allowance this request wins
// (claimRecoveryProbe), right before the attempt goes out. One whose
// allowance another request took first is passed over for the next.
func (s Server) claimRecoveryProbeCandidate(ctx context.Context, provider accounts.Provider, poolModel string, tried map[string]struct{}) (accounts.Account, bool) {
	for {
		probe, ok := s.oauthRecoveryProbeCandidate(ctx, provider, poolModel, tried)
		if !ok {
			return accounts.Account{}, false
		}
		if s.claimRecoveryProbe(probe, poolModel) {
			if s.Logger != nil {
				s.Logger.Warn("usage-limit retry probing an account whose exhaustion mark has lapsed",
					"provider", provider, "account", probe.ID, "pool", selectacct.ModelKey(poolModel))
			}
			return probe, true
		}
		tried[probe.ID] = struct{}{}
	}
}

// claimRecoveryProbe consumes the recovery-probe allowance of account. False
// means the allowance is gone -- another request probed first, or a new mark
// landed -- and the attempt must not go.
func (s Server) claimRecoveryProbe(account accounts.Account, poolModel string) bool {
	if s.SchedulerRef == nil {
		return false
	}
	_, claimed := s.SchedulerRef.RunIfAccountNotBlocked(
		schedulerAccountProvider(account.Provider), account.ID, poolModel, time.Now(), func() {})
	return claimed
}
