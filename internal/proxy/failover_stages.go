package proxy

import (
	"context"
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// fableFallbackResponse swaps the pool's give-up response for one served by the
// Fable fallback chain: Bedrock, then the dedicated API key, then a peer
// account with Fable left (PATCHES §116), then the Opus quota pool on the same
// subscription, then the peer pool. Returns false when no stage is armed for
// this request or every stage declined, in which case the caller returns its
// original response.
//
// The Opus and peer stages are this fork's terminal stages: they move the
// turn (and, on a 2xx, the session's pin or a peer hold) to another
// subscription account, so they run only where the local pool is spent
// (localPoolStagesAllowed). Upstream's version of this function is the Fable
// chain alone, and its transient-throttle give-up (#645) relies on that.
//
// keyOnly: Anthropic refused this client on a subscription credential
// (upstream #671), so the request stays on per-token keys -- the Fable
// chain's Bedrock and dedicated key -- and never reaches an OAuth account,
// here or on a peer.
func (t usageLimitRetryTransport) fableFallbackResponse(giveUp *http.Response, accountID, reason string, keyOnly bool) (*http.Response, bool) {
	var fallback *http.Response
	ok := false
	stage := "chain"
	if t.fableFallback != nil {
		fallback, ok = t.fableFallback()
	}
	terminal := localPoolStagesAllowed(reason) && !keyOnly
	if !ok && t.fablePeers != nil && terminal {
		fallback, ok = t.fablePeers(reason)
		stage = "remote_fable"
	}
	if !ok && t.opusSubstitute != nil && terminal {
		// Opus is the chain's last stage: Bedrock and the dedicated API key keep
		// priority when configured. Overload is excluded on purpose - a 529 is an
		// Anthropic-wide capacity problem, not an account quota problem, so a
		// different model cannot help and retrying there would only amplify load
		// during an incident.
		fallback, ok = t.opusSubstitute(reason)
		stage = "opus"
	}
	if !ok && t.remotePool != nil && terminal {
		// Terminal stage: every local account is spent, so hand the request to
		// the peer pool. Overload is excluded for the same reason Opus excludes
		// it -- a 529 is an Anthropic-wide capacity event, and the peer dials
		// the same api.anthropic.com with different accounts, so forwarding
		// cannot help and would amplify load during an incident.
		fallback, ok = t.remotePool(reason)
		stage = "remote"
	}
	if !ok {
		return nil, false
	}
	if t.logger != nil {
		giveUpStatus := 0
		if giveUp != nil {
			giveUpStatus = giveUp.StatusCode
		}
		// The remote stage gets its own line. The Fable message is a monitoring
		// contract asserted by the Fable tests, and it would be actively wrong
		// on a forwarded Codex request, which is neither Fable nor a chain stage.
		message := "serving claude fable via fallback chain"
		if stage == "remote" || stage == "remote_fable" {
			message = "local pool gave up; forwarded to remote pool"
		}
		t.logger.Warn(message,
			"agent", t.agent,
			"session", t.session,
			"account", accountID,
			"reason", reason,
			"stage", stage,
			"pool_status", giveUpStatus,
			"fallback_status", fallback.StatusCode)
	}
	if giveUp != nil && giveUp.Body != nil {
		_ = giveUp.Body.Close()
	}
	// The fallback chain is not the subscription account that produced the
	// rejected response, so prevent passive response capture from attributing
	// the fallback result to that account.
	return tagRoutedResponseAccount(fallback, accounts.Account{Provider: t.provider}), true
}

// localPoolStagesAllowed reports whether a give-up reason may run the Opus
// substitution and the peer pool. Not on "overload": a 529 is an
// Anthropic-wide capacity event, so another model or another daemon's
// accounts cannot help and would only add load during an incident. Not on
// "transient_throttle": a limited-not-spent 429 on two accounts is a
// request-scoped burst (upstream #582/#645 hands it back to the client's
// backoff); the session keeps its account (P8, PATCHES §20, §31), and the
// Opus stage commits a forced move while the peer stage sets a hold.
func localPoolStagesAllowed(reason string) bool {
	return reason != "overload" && reason != "transient_throttle"
}

// forcedSwitchToPeer is owner rule P8 inside local failover: the account this
// turn was on was FORCED off it (a spent window, a dead credential), so the
// next account is chosen across every pool, not just this one. When a peer
// account outranks the local failover candidate, the peer serves the turn
// (targeted, through the same refusal loop as every entry point, with next
// still in every recompute) instead of the local retry. A transient switch --
// limited, not spent -- keeps today's local failover: nothing moved, so
// nothing is recomputed.
func (t usageLimitRetryTransport) forcedSwitchToPeer(giveUp *http.Response, accountID string, next accounts.Account, sw accountSwitch) (*http.Response, bool) {
	if sw.Kind != switchForced || t.crossPool == nil {
		return nil, false
	}
	fallback, ok := t.crossPool(next, sw.Reason)
	if !ok {
		return nil, false
	}
	if t.logger != nil {
		giveUpStatus := 0
		if giveUp != nil {
			giveUpStatus = giveUp.StatusCode
		}
		t.logger.Warn("forced off local account; a peer account outranks the local failover",
			"agent", t.agent,
			"session", t.session,
			"account", accountID,
			"reason", sw.Reason,
			"local_next", next.ID,
			"pool_status", giveUpStatus,
			"fallback_status", fallback.StatusCode)
	}
	if giveUp != nil && giveUp.Body != nil {
		_ = giveUp.Body.Close()
	}
	// Served by a peer, not by the account that produced the rejection: no
	// passive capture may attribute it to that account (see fableFallbackResponse).
	return tagRoutedResponseAccount(fallback, accounts.Account{Provider: t.provider}), true
}

// claudeCreditPoolExhausted503 answers a Claude give-up whose last account
// was an API key with a spent credit balance with sr's own 503 and the pool's
// next reset (upstream #598, #530), never Anthropic's billing 400. The 503 is
// no account's answer, so it carries an empty routed account like every
// fallback stage: nothing is marked on or debited to the account the turn
// started on, and the hold never holds it (PATCHES §58: "never held: ... an
// exhausted pool's 503").
func (t usageLimitRetryTransport) claudeCreditPoolExhausted503(giveUp *http.Response, req *http.Request) (*http.Response, bool) {
	if t.server == nil || t.provider != accounts.ProviderClaude {
		return nil, false
	}
	allCandidates := filterAccountsForProvider(t.server.accountListContext(req.Context()), t.provider)
	poolErr := t.server.poolExhaustedError(t.provider, allCandidates, t.poolModel)
	if giveUp != nil && giveUp.Body != nil {
		_ = giveUp.Body.Close()
	}
	return tagRoutedResponseAccount(t.server.poolExhaustedResponse(poolErr, req), accounts.Account{Provider: t.provider}), true
}

// admissionSpill picks the account a request should move to when its own
// account's admission queue is too long for it, which is longer for a warm one,
// whose chat is cached there (shouldSpill): the least-loaded Claude subscription
// account of the same auth mode that would admit it now and has headroom for
// the pool model. It returns false to keep the request where it is.
// movesSession is a spill that lands the
// session itself and must skip a closed queue as any placement does; a spill
// that leaves the pin where it is may still land on one.
func (t usageLimitRetryTransport) admissionSpill(ctx context.Context, accountID string, tried map[string]struct{}, warm, movesSession bool) (accounts.Account, *admissionLease, bool) {
	s := t.server
	if s == nil || s.admission == nil || s.CredentialBroker != nil || t.provider != accounts.ProviderClaude ||
		t.attempt == nil || !t.attempt.replayable() {
		return accounts.Account{}, nil, false
	}
	provider := schedulerAccountProvider(t.provider)
	if !s.admission.shouldSpill(admissionKeyFor(provider, accountID, t.poolModel), warm) {
		return accounts.Account{}, nil, false
	}
	all := filterAccountsForProvider(s.accountListContext(ctx), t.provider)
	authMode := accounts.AuthModeOAuth
	for _, candidate := range all {
		if candidate.ID == accountID {
			authMode = candidate.AuthMode
			break
		}
	}
	// WithReserves: a spill target must see the owner's holdout like every
	// other pick does (PATCHES §20, the "holdout leaks"). Without it Reserve
	// read 0, the holdout was inert, and the held-out account -- idle, since
	// selection starts nothing on it, so the least loaded -- was the first
	// target a fanned-out session's overflow found.
	scheduler := s.withCapacityMarks(s.scheduler().ForModel(t.poolModel).WithReserves(s.AccountReserves).
		WithClosedAccounts(s.admissionGate().closedAccounts()), t.provider, t.poolModel, codexServiceTierFromContext(ctx))
	now := time.Now()
	skip := map[string]struct{}{}
	for {
		var best accounts.Account
		bestLoad := -1
		for _, candidate := range all {
			if candidate.ID == accountID || candidate.AuthMode != authMode {
				continue
			}
			if _, ok := tried[candidate.ID]; ok {
				continue
			}
			if _, ok := skip[candidate.ID]; ok {
				continue
			}
			candidateProvider := schedulerAccountProvider(candidate.Provider)
			if s.SchedulerRef != nil {
				if _, blocked := s.SchedulerRef.ExplicitBlockedUntilFor(candidateProvider, candidate.ID, t.poolModel, now); blocked {
					continue
				}
			}
			// Evicted is the one verdict for a spent window and the holdout
			// (it honours the §60 final-day release), applied to subscription
			// accounts as oauthRetryCandidate applies it; the spill starts this
			// request on the account, so it must not be either.
			if (candidate.AuthMode == accounts.AuthModeOAuth && scheduler.Evicted(candidateProvider, candidate.ID)) ||
				!scheduler.UsableForStickySession(candidateProvider, candidate.ID) || scheduler.PinOnly(candidateProvider, candidate.ID) {
				continue
			}
			if movesSession && candidate.AuthMode == accounts.AuthModeOAuth && scheduler.QueueClosed(candidateProvider, candidate.ID) {
				continue
			}
			free, load := s.admission.freeLoad(admissionKeyFor(candidateProvider, candidate.ID, t.poolModel))
			if !free {
				continue
			}
			if bestLoad < 0 || load < bestLoad {
				best, bestLoad = candidate, load
			}
		}
		if bestLoad < 0 {
			return accounts.Account{}, nil, false
		}
		// Another spiller may have taken the slot since freeLoad looked.
		lease, ok := s.admission.tryAcquire(admissionKeyFor(schedulerAccountProvider(best.Provider), best.ID, t.poolModel), admissionSessionKey{agent: t.agent, session: t.session})
		if !ok {
			skip[best.ID] = struct{}{}
			continue
		}
		if best.AuthMode == accounts.AuthModeAPIKey {
			return best, lease, true
		}
		refreshed, err := s.refreshAccount(ctx, best)
		if err != nil {
			lease.release()
			if ctx.Err() != nil {
				return accounts.Account{}, nil, false
			}
			skip[best.ID] = struct{}{}
			continue
		}
		return refreshed, lease, true
	}
}
