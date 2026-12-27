package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

type usageLimitRetryTransport struct {
	// Attribution (PATCHES section 20): RoundTrip tags every response it
	// returns with the account that produced it -- the failover account after
	// a failover, an EMPTY account for a fallback stage (Bedrock, API key,
	// Opus substitute, peer) -- and ModifyResponse attributes the response,
	// and any exhaustion mark it implies, to that account rather than to the
	// one the handler started with. The tag (routedResponseAccount) replaced
	// the fork's `answered` pointer so there is one mechanism, and it is the
	// one the Azure/egress transports wrapped around this one also read.
	base              http.RoundTripper
	server            *Server
	logger            *slog.Logger
	provider          accounts.Provider
	agent             string
	session           string
	userEmail         string
	account           string
	accountCredential string
	method            string
	path              string
	upstream          string
	maxAttempts       int
	// commitFirstSuccess means pre-request refresh selected an alternate
	// provisionally. Its first 2xx must commit stickiness even though this
	// transport has not yet performed a response-level retry.
	commitFirstSuccess bool
	// expectedAccount is the sticky assignment this request started from. The
	// delayed success commit uses compare-and-swap so it cannot overwrite a
	// newer forced/admin move while a response body is still streaming.
	expectedAccount   string
	pendingMoveReason accountMoveReason
	// peerForwarded: a peer daemon forwarded this turn (nonzero X-Pool-Hop).
	// It never waits for an automatic claim (§93.2): the forwarder gives up
	// on headers after remotePoolResponseHeaderTimeout.
	peerForwarded bool
	// placement is the turn's placement in flight (PATCHES §117), moved to
	// the account each attempt is sent on.
	placement *turnPlacement
	// sleep waits for the backoff duration or until the context is cancelled.
	// Injectable for tests; nil means a real timer wait.
	sleep func(context.Context, time.Duration) error
	// now reads the clock (the transient-429 Retry-After). Injectable for
	// tests; nil means time.Now.
	now func() time.Time
	// poolModel is the canonicalized quota-pool model for this request (e.g.
	// "claude-fable"); failover scores candidates against that pool so an
	// account whose pool is cooked but whose base windows are healthy is not
	// retried for a model it cannot serve.
	poolModel string
	// fableFallback, when set, serves the request via the Fable fallback chain
	// (Bedrock, then the dedicated Anthropic API key) once the subscription
	// pool gives up. Set only for Claude Fable requests with a chain configured;
	// it also restricts account failover to OAuth accounts so metered API-key
	// pool accounts never preempt the Bedrock stage.
	fableFallback func() (*http.Response, bool)
	// fablePeers, when set, serves this Fable request as Fable on the best
	// peer account with Fable left, once the local Fable pool and the
	// Bedrock/API-key stages have given up, before opusSubstitute (PATCHES
	// §116). Nil unless this turn may go to a peer.
	fablePeers func(reason string) (*http.Response, bool)
	// opusSubstitute, when set, re-serves this Fable request from the Opus
	// quota pool once the Fable pool has given up and the Bedrock/API-key
	// stages have declined or are unconfigured. It runs at most once per
	// client request and only replaces the pool's response on a clean 2xx.
	opusSubstitute func(reason string) (*http.Response, bool)
	// remotePool, when set, hands the request to a peer Subrouter daemon once
	// this daemon's own pool has given up. Unlike the two stages above it is not
	// Fable-specific and is armed for every model, because a spent local pool is
	// spent for everything. Nil unless a peer is configured.
	remotePool func(reason string) (*http.Response, bool)
	// crossPool, when set, places a FORCED switch (classifyAccountSwitch: a
	// spent window, a dead credential) on the ONE cross-pool ranking (PATCHES
	// §31, D7): the session cannot stay, so where it goes is recomputed across
	// everything this daemon can see (owner rule P8) -- next, the local
	// failover's candidate, and every peer account. When a peer account wins it
	// serves the turn, targeted, and a refusal recomputes with next still in
	// the ranking; false whenever next wins, and local failover continues on
	// it (forcedSwitchAcrossPools). A transient failover (limited, not spent)
	// never consults it. Nil unless this turn may go to a peer.
	crossPool func(next accounts.Account, reason string) (*http.Response, bool)
	// budget is the request's shared pool-retry allowance; attempt is the
	// request's shared state, set by upstreamLayers.build (nil when the layer
	// is constructed on its own): see replayablePostRetryTransport.
	budget  *attemptBudget
	attempt *upstreamAttempt
}

// providerOverloadMaxRetries bounds same-account overload retries for providers
// whose overload signal is not account-specific (Anthropic 5xx/529 and Kimi
// 429). Small on purpose: Subrouter absorbs brief blips without stacking long
// waits on top of the client's retry budget or amplifying a sustained outage.
const providerOverloadMaxRetries = 2

// A healthy Claude account can return a non-quota 429 during a short request
// burst. Keep the session on that account for a couple of quick retries so a
// transient throttle does not discard its warm prompt cache.
const claudeTransient429MaxRetries = 2

// claudeTransient429Backoff returns the short delay before a same-account
// retry after a transient Claude 429 without a longer provider hint.
func claudeTransient429Backoff(retry int) time.Duration {
	if retry <= 0 {
		return 250 * time.Millisecond
	}
	return time.Second
}

// providerOverloadMaxWait caps a single overload backoff wait, including one
// requested via Retry-After, so a pathological header cannot hold a proxied
// request hostage.
const providerOverloadMaxWait = 10 * time.Second

// providerOverloadBackoff picks the wait before an overload retry: Retry-After
// when the upstream sent one (capped), else 1s << retry (1s, 2s, ...).
func providerOverloadBackoff(header http.Header, retry int) time.Duration {
	return providerOverloadBackoffAt(header, retry, time.Now())
}

func providerOverloadBackoffAt(header http.Header, retry int, now time.Time) time.Duration {
	if retryAt := parseRetryAfter(strings.TrimSpace(claudeHeaderGet(header, "Retry-After")), now); !retryAt.IsZero() {
		wait := retryAt.Sub(now)
		if wait > providerOverloadMaxWait {
			return providerOverloadMaxWait
		}
		return wait
	}
	wait := time.Second << retry
	if wait > providerOverloadMaxWait {
		return providerOverloadMaxWait
	}
	return wait
}

// sleepCtx waits for d or until ctx is cancelled, using the injected sleep when
// present (tests) and a real timer otherwise.
func (t usageLimitRetryTransport) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t usageLimitRetryTransport) sleepCtx(ctx context.Context, d time.Duration) error {
	if t.sleep != nil {
		return t.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// responseUsageLimited separates "try another account for this request" from
// "hold this account out of later routing." Some providers reuse one status
// for quota and transient capacity, so a single boolean silently cooks healthy
// accounts.
func (t usageLimitRetryTransport) responseUsageLimited(response *http.Response) (limited, exhausted, credentialFailure bool, err error) {
	if t.provider == accounts.ProviderClaude {
		if response == nil {
			return false, false, false, nil
		}
		// Fail over on a hard status (429/401) OR on the authoritative
		// out-of-quota header even when the upstream answered 200 via overage.
		// Anthropic serves a "rejected" account through paid overage and returns
		// 200, but Claude Code reads anthropic-ratelimit-unified-status=rejected
		// and hard-blocks the user, so a 200 from a rejected account is unusable
		// from the client's view and must be rerouted to a healthy account.
		limited = claudeAccountUnusableStatus(response.StatusCode) || claudeResponseRejectedForPool(response.Header, t.poolModel)
		return limited, limited && claudeAccountExhaustedByResponseForPool(response.StatusCode, response.Header, t.poolModel),
			response.StatusCode == http.StatusUnauthorized, nil
	}
	if response == nil {
		return false, false, false, nil
	}
	if _, keyedProvider := keyedProviderFor(t.provider); keyedProvider {
		credentialFailure, err = responseKeyedCredentialFailure(response)
		if err != nil || credentialFailure {
			return credentialFailure, credentialFailure, credentialFailure, err
		}
	}
	switch t.provider {
	case accounts.ProviderDeepSeek:
		// DeepSeek documents 402 as exhausted balance and 429 as a transient
		// request-rate limit. Both may use an alternate key for this replay, but
		// only 402 should poison later routing.
		switch response.StatusCode {
		case http.StatusPaymentRequired:
			return true, true, false, nil
		case http.StatusTooManyRequests:
			return true, false, false, nil
		default:
			return false, false, false, nil
		}
	case accounts.ProviderKimi:
		limited, exhausted, err = responseKimiUsageLimit(response)
		return limited, exhausted, false, err
	case accounts.ProviderCodex:
		// Codex can return a headerless 429 for a short request burst. Treat it
		// as request-scoped failover, but do not poison the account scheduler;
		// only an explicit usage_limit_reached payload (or an account refusal,
		// below) marks exhaustion. After a burst the account only ranks last
		// for a while (restingCodex, PATCHES §35.3). The body must be read HERE
		// (upstream #399): when the failover succeeds, the passive response
		// inspection only ever sees the replacement's 200, so this is the one
		// place the refusal is visible. Without the exhaustion mark the
		// account keeps taking new sessions, each paying a 429 and a failover
		// until its reset -- days for a weekly window, and for a workspace
		// spend cap or depleted credits indefinitely, since wham/usage reports
		// the member's own windows as healthy and no sweep catches it.
		//
		// A body that cannot be read is no evidence either way. Upstream hands
		// the read error back, which makes the transport return the 429 to the
		// client instead of failing over; the status alone always earned a
		// failover here, so it keeps that and simply does not mark it exhausted.
		//
		// A 429 whose code says the account itself cannot serve (a plan
		// without Codex, no quota left: codexAccountRefusalJSON) is marked
		// the same way (PATCHES §35). Unmarked, it read as a burst, and since
		// §35 a burst keeps the session's account, so every turn of a session
		// pinned to a lapsed account paid the 429 and a failover, for good.
		if response.StatusCode == http.StatusTooManyRequests {
			exhausted, err := responseUsageLimit(response)
			if err != nil {
				return true, false, false, nil
			}
			if !exhausted {
				exhausted = codexAccountRefusalJSON(peekResponseBodyPrefix(response))
			}
			return true, exhausted, false, nil
		}
		if response.StatusCode == http.StatusUnauthorized {
			return true, true, true, nil
		}
	}
	// API-key providers commonly use a plain 429 for either account credit
	// exhaustion or a temporary key-specific allocation throttle. In both cases
	// another separately funded key may still work, so fail over immediately.
	// The scheduler mark uses Retry-After when present and otherwise self-expires
	// after its short default TTL.
	_, keyedProvider := keyedProviderFor(t.provider)
	if keyedProvider && response.StatusCode == http.StatusTooManyRequests {
		return true, true, false, nil
	}
	limited, err = responseUsageLimit(response)
	return limited, limited, false, err
}

// RoundTrip is roundTrip, and then, for each wall a refusal on the way met
// (PATCHES §93.1) that the turn did not wait on (§93.2), a claim considered
// with what the turn got.
func (t usageLimitRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var walls []autoResetWall
	response, err := t.roundTrip(req, &walls)
	if len(walls) > 0 && t.server != nil {
		for _, wall := range walls {
			if !wall.decided {
				t.server.autoResetAtTheWall(wall, t.server.autoResetTurnAfterFailover(wall.account, response, err))
			}
		}
		response = markAutoResetWallsSeen(response)
	}
	return response, err
}

func (t usageLimitRetryTransport) roundTrip(req *http.Request, walls *[]autoResetWall) (*http.Response, error) {
	maxAttempts := t.maxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if t.attempt == nil {
		t.attempt = standaloneUpstreamAttempt(req, t.server, accounts.Account{
			ID: t.account, Provider: t.provider, CredentialVersion: t.accountCredential,
		}, t.budget)
		t.attempt.provider, t.attempt.path, t.attempt.poolModel = t.provider, t.path, t.poolModel
	}
	a := t.attempt
	attemptReq := req
	accountID := t.account
	accountCredential := t.accountCredential
	tried := map[string]struct{}{}
	// outerMoved: the layer above moved this request off t.account before this
	// one ran, so why the session left its account -- and whether the pin
	// follows -- is that layer's to judge (commitSuccessfulFailover).
	outerMoved := false
	selected := a.current()
	if selected.ID == "" || selected.ID == accountID {
		// A layer that still names its switch on the context (upstream #371's
		// hand-off) is read the same way.
		if moved, ok := attemptAccount(req.Context()); ok {
			selected = moved
		}
	}
	if selected.ID != "" && selected.ID != accountID {
		// An outer layer (Codex overload failover) already moved this request
		// to another account and set its auth headers. Keep the original out
		// of this attempt's failover too: the outer layer rejected it.
		// Upstream #371, the prerequisite of #389's same-account replay
		// (PATCHES section 27): without it a quota/auth failure from the
		// replacement was charged to the account that was merely overloaded.
		if accountID != "" {
			tried[accountID] = struct{}{}
		}
		accountID = selected.ID
		accountCredential = selected.CredentialVersion
		outerMoved = true
	}
	if accountID != "" {
		tried[accountID] = struct{}{}
	}
	// Claude and Kimi overload is retried on the same account a few times
	// (providerOverloadMaxRetries, 1 s then 2 s), then passed through: the
	// fork's hold (PATCHES §58) runs a 5xx turn again, and a 529 goes to the
	// client's own retry. Upstream #389's eight-minute Claude ladder and its
	// opt-in reroute are not wired in here (PATCHES §27 left them undecided,
	// and §58 is built on the short ladder).
	overloadRetries := 0
	// quotaFailedOver: a usage-limit/model/credential failover moved the
	// request (upstream #532), so an admission spill afterwards does not keep
	// the session where the failover left it. failoverReason names the move
	// for the commit's log line. Whether the pin moves at all is the fork's
	// forced/transient rule (firstLeave, commitSuccessfulFailover).
	quotaFailedOver := false
	failoverReason := accountMoveUsageLimit
	// claudeThirdPartyKeyOnly: Anthropic refused this client on a
	// subscription account (claude_third_party.go, upstream #671), so every
	// later move of this request goes to another API key, never back to an
	// OAuth account.
	claudeThirdPartyKeyOnly := a.budget != nil && a.budget.claudeThirdPartyKeyOnly.Load()
	// claudeThirdPartyRedirected: this pass moved a key-only request off the
	// OAuth account it was addressed to before its first send, so a success
	// on its first attempt must still move the session to the key.
	claudeThirdPartyRedirected := false
	claudeTransient429Retries := 0
	claudeTransient429Rerouted := a.budget != nil && a.budget.claudeTransient429Rerouted.Load()
	sealedStripped := false
	// replayReq is what later attempts rebuild from. It starts as the client's
	// request and becomes the stripped one once sealed reasoning is dropped,
	// so a failover that re-reads the body does not send the unreadable blob
	// again (a 400 while healthy accounts remain).
	replayReq := req
	// spilledFrom is the sticky account an admission spill moved this
	// request off. Such a request never moves the session, whatever later
	// answers it: the sticky account was only busy (upstream #609).
	spilledFrom := ""
	defer a.releaseReserved()
	// firstLeave is why this turn first left the account it was placed on
	// (classifyAccountSwitch, PATCHES §31 / owner rule P8). Only a FORCED
	// leave may move the session's pin to the replacement; see
	// commitSuccessfulFailover.
	var firstLeave accountSwitch
	noteLeave := func(previousAccount string, evidence accountSwitchEvidence) {
		if previousAccount == t.account && firstLeave.Kind == switchNone {
			firstLeave = classifyAccountSwitch(evidence)
		}
	}
	// noteRouted debits a replacement the request is readdressed to before
	// any answer (PATCHES §26: every routed request debits its account), as
	// the usage-limit failover below does. The pre-check, the admission
	// spill and the admission-rejected failover used to send on accounts
	// nothing had debited, so the account serving them read as unloaded.
	noteRouted := func(id string) {
		if t.server != nil && t.server.SchedulerRef != nil && id != "" {
			t.server.SchedulerRef.NoteRouted(schedulerAccountProvider(t.provider), id)
		}
	}
	// sentOn: accounts a physical attempt of this pass reached the upstream
	// on, so a later admission rejection there does not give back the debit
	// that attempt took.
	sentOn := map[string]struct{}{}
	// moveDebit moves the live debit when the request is readdressed before
	// anything was sent on the account it leaves (PATCHES §58: an attempt the
	// upstream never served gives its debit back), so the account that
	// serves reads loaded and the one left behind does not.
	moveDebit := func(from, to string) {
		if _, sent := sentOn[from]; !sent && t.server != nil {
			t.server.refundUnservedDebit(t.provider, from)
		}
		noteRouted(to)
	}
	// probeSent: the attempt in flight is the recovery probe, the turn's last
	// resort. Whatever it answers is returned.
	probeSent := false
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		// A turn for an account whose automatic claim is running waits for it
		// first, in place (PATCHES §93.2).
		if t.autoResetWaitsInPlace(req) {
			t.server.autoResetWaitBeforeSend(req.Context(), t.provider, accountID)
		}
		// A denial can arrive while another request still holds the sticky
		// assignment. Re-check the controller immediately before every physical
		// attempt so queued concurrent callers move to a different credential
		// instead of repeating the denied upstream request.
		if a.replayable() && t.server != nil && t.server.SchedulerRef != nil {
			if _, blocked := t.server.SchedulerRef.ExplicitBlockedUntilFor(
				schedulerAccountProvider(t.provider), accountID, t.poolModel, time.Now(),
			); blocked {
				tried[accountID] = struct{}{}
				var next accounts.Account
				var pickErr error
				if claudeThirdPartyKeyOnly {
					var ok bool
					if next, ok = t.server.claudeAPIKeyRetryCandidate(req.Context(), t.poolModel, tried); !ok {
						return claudeThirdPartyExtraUsageResponse(nil, attemptReq), nil
					}
				} else {
					next, pickErr = t.server.oauthRetryCandidate(req.Context(), t.provider, t.agent, t.session, t.userEmail, t.poolModel, tried, t.fableFallback != nil, false)
				}
				// No alternate (pickErr): upstream (#544) returns pickErr, a
				// transport error. In this fork the attempt goes to the marked
				// account anyway, so its answer takes the give-up below (the
				// fallback stages, the recovery probe, then the pool's own
				// 429; PATCHES §11, §44.4), the answer an outer replay of this
				// request got before the pre-check existed.
				if pickErr == nil {
					nextReq, replayErr := a.replay(replayReq, &next)
					if replayErr != nil {
						return nil, replayErr
					}
					// The mark another request set is evidence the account
					// cannot serve now: a forced leave (P8), like the answer
					// that set it.
					noteLeave(accountID, accountSwitchEvidence{Exhausted: true})
					moveDebit(accountID, next.ID)
					accountID = next.ID
					accountCredential = next.CredentialIdentity()
					tried[accountID] = struct{}{}
					attemptReq = nextReq
					quotaFailedOver = true
					failoverReason = accountMoveCredential
					continue
				}
			}
		}
		// An outer layer (transport replay) re-sends its own input, addressed
		// to the subscription account that refused this client. Keep a
		// key-only request on API keys before anything is sent.
		if claudeThirdPartyKeyOnly && t.server != nil &&
			t.server.claudeAuthMode(accounts.Account{ID: accountID}) != accounts.AuthModeAPIKey {
			tried[accountID] = struct{}{}
			next, ok := t.server.claudeAPIKeyRetryCandidate(req.Context(), t.poolModel, tried)
			if !ok {
				return claudeThirdPartyExtraUsageResponse(nil, attemptReq), nil
			}
			nextReq, replayErr := a.replay(replayReq, &next)
			if replayErr != nil {
				return nil, replayErr
			}
			noteLeave(accountID, accountSwitchEvidence{ModelUnsupported: true})
			// The subscription account answered this request in the pass
			// before the replay: its debit stands; only the key takes one.
			noteRouted(next.ID)
			accountID = next.ID
			accountCredential = next.CredentialIdentity()
			tried[accountID] = struct{}{}
			attemptReq = nextReq
			quotaFailedOver = true
			failoverReason = accountMoveCredential
			claudeThirdPartyRedirected = true
		}
		// Where its account's queue is too long for it (shouldSpill), this request
		// goes to the least-loaded account with a free slot instead, holding that
		// slot. A chat that is cached on its account waits longest, and is lent for
		// this one request. A chat that was placed just now is cached nowhere, so it
		// lives where it is served. The account it leaves stays out of tried: it never
		// answered, so a later quota failover may still come back to it.
		// A failover moves the pin only where commitSuccessfulFailover will:
		// a Claude transient 429 serves its one turn and keeps the pin, so a
		// spill after it lands no session.
		atHome := accountID == t.account && !t.commitFirstSuccess
		placedNow := atHome && t.placement.ranked()
		warm := atHome && !placedNow
		carriesMove := t.commitFirstSuccess || placedNow || (quotaFailedOver && !transientFailoverKeepsPin(t.provider, t.commitFirstSuccess, firstLeave))
		if next, lease, ok := t.admissionSpill(req.Context(), accountID, tried, warm, spilledFrom == "" && carriesMove); ok {
			nextReq, replayErr := a.replay(replayReq, &next)
			if replayErr != nil {
				lease.release()
			} else {
				if t.logger != nil {
					t.logger.Info("admission spill",
						"agent", t.agent,
						"session", t.session,
						"from_account", accountID,
						"to_account", next.ID,
						"pool_model", t.poolModel)
				}
				t.server.admission.noteSpill(admissionKeyFor(schedulerAccountProvider(t.provider), accountID, t.poolModel), lease.key, admissionSessionKey{agent: t.agent, session: t.session})
				a.reserve(lease)
				// A request that already failed over off a paused or
				// exhausted sticky account must still move the session, and
				// so must one whose selection was already moving the session
				// off a spent pin (commitFirstSuccess, PATCHES §25): it was
				// leaving that pin anyway, and the account that serves it
				// takes the pending move.
				if warm {
					spilledFrom = accountID
				}
				if placedNow {
					t.commitFirstSuccess, t.pendingMoveReason = true, accountMovePlacement
				}
				moveDebit(accountID, next.ID)
				accountID = next.ID
				accountCredential = next.CredentialIdentity()
				tried[accountID] = struct{}{}
				attemptReq = nextReq
			}
		}
		addressed := accounts.Account{ID: accountID, Provider: t.provider, CredentialVersion: accountCredential}
		// The turn counts where this attempt is sent, after any failover or
		// spill (PATCHES §117).
		t.placement.servedLocally(addressed)
		response, err := a.send(base, attemptReq, addressed)
		if !admissionRejected(err) {
			sentOn[accountID] = struct{}{}
		}
		response = tagRoutedResponseAccount(response, addressed)
		response = tagFailoverLeave(response, firstLeave)
		// The admission limiter turned this account away before any upstream
		// call (its queue is full, or it is paused after a rate limit). Nothing
		// was sent, so another account can take the request; answering 503
		// held whole sessions on one paused account while others had room.
		if admissionRejected(err) && a.replayable() && req.Context().Err() == nil &&
			attempt < maxAttempts && t.server != nil {
			tried[accountID] = struct{}{}
			queueFull := errors.Is(err, errAdmissionQueueFull) && !errors.Is(err, errAdmissionPaused)
			keepsPin := queueFull && (spilledFrom != "" || (!quotaFailedOver && !t.commitFirstSuccess))
			// With the holdout (WithReserves), or a paused account inside the
			// owner's reserve read as a transient leave.
			evicted := evictionCause(t.server.scheduler().ForModel(t.poolModel).WithReserves(t.server.AccountReserves), addressed)
			var next accounts.Account
			var pickErr error
			switch {
			case claudeThirdPartyKeyOnly:
				var ok bool
				if next, ok = t.server.claudeAPIKeyRetryCandidate(req.Context(), t.poolModel, tried); !ok {
					return claudeThirdPartyExtraUsageResponse(nil, attemptReq), nil
				}
			case keepsPin:
				next, pickErr = t.server.oauthOverflowCandidate(req.Context(), t.provider, t.poolModel, tried, t.fableFallback != nil)
			default:
				next, pickErr = t.server.oauthRetryCandidate(req.Context(), t.provider, t.agent, t.session, t.userEmail, t.poolModel, tried, t.fableFallback != nil, evicted == "")
			}
			if pickErr == nil {
				if nextReq, replayErr := a.replay(replayReq, &next); replayErr == nil {
					if t.provider == accounts.ProviderClaude && claudeTransient429Retries > 0 {
						claudeTransient429Rerouted = true
						if a.budget != nil {
							a.budget.claudeTransient429Rerouted.Store(true)
						}
					}
					if t.logger != nil {
						t.logger.Warn("admission rejected the account; failing over",
							"agent", t.agent, "session", t.session, "from_account", accountID,
							"to_account", next.ID, "reason", err.Error(), "attempt", attempt)
					}
					// A full queue means the account is busy, not out of quota:
					// overflow only this request, as a spill does, so the
					// session keeps the account that holds its prompt cache.
					// A paused account moves the session only when the
					// scheduler holds it evicted (a spent window, the owner's
					// holdout); a pause for a short throttle is transient and
					// the pin stays (PATCHES §20, P8). A busy account is never
					// an eviction.
					if queueFull {
						t.server.admission.noteQueueFullOverflow(admissionSessionKey{agent: t.agent, session: t.session})
						// A move selection already started (commitFirstSuccess)
						// still commits to the account that serves (§25).
						if spilledFrom == "" && !quotaFailedOver && !t.commitFirstSuccess {
							spilledFrom = accountID
						}
					} else {
						if evicted != "" {
							noteLeave(accountID, accountSwitchEvidence{Evicted: evicted})
							quotaFailedOver = true
							failoverReason = accountMoveCapacity
						} else {
							noteLeave(accountID, accountSwitchEvidence{UsageLimited: true})
						}
					}
					// Nothing was sent on the rejected account: its debit
					// comes back, and the replacement takes one.
					moveDebit(accountID, next.ID)
					accountID = next.ID
					accountCredential = next.CredentialIdentity()
					tried[accountID] = struct{}{}
					attemptReq = nextReq
					continue
				}
			}
		}
		if err != nil || !a.replayable() || req.Context().Err() != nil {
			return response, tagRoutedAttemptError(err, attemptReq, addressed)
		}
		// Anthropic overload (529/5xx): retry the SAME account after a bounded
		// backoff. Overload is API-wide, not account-specific, so no failover, no
		// exhaustion-marking, and no failover-budget consumption. Once the small
		// overload budget is spent the 5xx passes through and the client's own
		// backoff takes over (and the hold, PATCHES §58, for a 5xx). A 5xx that
		// carries the rejected unified-status header is NOT overload-retried:
		// rejected means this account is out of quota regardless of HTTP
		// status, so it falls through to the usage-limit path below and fails
		// over to a healthy account instead.
		// A 200 SSE stream whose first decisive event is overloaded_error is the
		// same overload arriving after the headers; nothing has reached the
		// client yet, so it is retried exactly like a 529 (upstream #372). The
		// same peek reads a stream that opens with a permission or credit
		// error (upstream #585, #598).
		claudeStreamOverload := false
		claudeStreamDenial := false
		claudeStreamCredit := false
		if t.provider == accounts.ProviderClaude {
			claudeStreamOverload = claudeStreamOverloaded(response)
			claudeStreamDenial = claudeStreamPersistentAuthorizationDenied(response)
			claudeStreamCredit = claudeStreamCreditExhausted(response)
			if t.server != nil {
				switch {
				case claudeStreamOverload:
					t.server.recordStreamFailure(attemptReq, a, addressed, "overloaded_error")
				case claudeStreamDenial:
					t.server.recordStreamFailure(attemptReq, a, addressed, "permission_error")
				case claudeStreamCredit:
					t.server.recordStreamFailure(attemptReq, a, addressed, "credit_exhausted")
				}
			}
		}
		claudeOverload := t.provider == accounts.ProviderClaude && !claudeResponseRejectedForPool(response.Header, t.poolModel) &&
			(claudeOverloadStatus(response.StatusCode) || claudeStreamOverload)
		kimiOverload := t.provider == accounts.ProviderKimi && response.StatusCode == http.StatusTooManyRequests
		if claudeOverload || kimiOverload {
			if overloadRetries >= providerOverloadMaxRetries {
				if fallback, ok := t.fableFallbackResponse(response, accountID, "overload", claudeThirdPartyKeyOnly); ok {
					return fallback, nil
				}
				return response, nil
			}
			if !a.consume() {
				return response, nil
			}
			wait := providerOverloadBackoff(response.Header, overloadRetries)
			overloadRetries++
			if t.logger != nil {
				t.logger.Warn("retrying after provider overload", "provider", t.provider, "agent", t.agent, "session", t.session, "account", accountID, "method", t.method, "path", t.path, "upstream", t.upstream, "status", response.StatusCode, "wait", wait.String(), "overload_retry", overloadRetries, "max_overload_retries", providerOverloadMaxRetries)
			}
			if response.Body != nil {
				_ = response.Body.Close()
			}
			markTrafficRetryPath(attemptReq.Context(), "same_account_overload")
			if sleepErr := t.sleepCtx(req.Context(), wait); sleepErr != nil {
				return nil, sleepErr
			}
			nextReq, replayErr := a.replay(replayReq, nil)
			if replayErr != nil {
				return nil, replayErr
			}
			// Preserve the CURRENT attempt's headers: after an earlier account
			// failover attemptReq carries that account's auth, and cloning from the
			// original req would silently revert to the first account.
			nextReq.Header = attemptReq.Header.Clone()
			attemptReq = nextReq
			attempt-- // retry the same account without spending a failover slot
			continue
		}
		// No paid-overage acceptance here: upstream 2269757 rewrote a rejected
		// 200 served from Claude extra usage to "allowed" once the pool was
		// weekly-cooked. The fork does not spend money on a turn, so a rejected
		// response stays rejected and fails over like any other.
		// A conversation that came back from another provider carries reasoning
		// that provider sealed, and OpenAI cannot read Azure's any more than
		// Azure could read OpenAI's. The client sees a hard 400 unless the
		// sealed items are dropped here, which is the same repair the Azure
		// route already performs in the other direction. It is not an account
		// problem, so it retries the same account without spending a failover
		// slot. It still spends the request-wide retry budget.
		if t.provider == accounts.ProviderCodex && !sealedStripped &&
			response.StatusCode == http.StatusBadRequest && a.replayable() {
			stripped, retryReq, handled := t.retryWithoutSealedReasoning(req, attemptReq, response)
			if handled {
				sealedStripped = true
				if stripped {
					if !a.consume() {
						return response, nil
					}
					attemptReq = retryReq
					replayReq = retryReq
					attempt--
					continue
				}
				return response, nil
			}
		}
		modelUnsupported := false
		var inspectErr error
		switch t.provider {
		case accounts.ProviderCodex:
			modelUnsupported, inspectErr = responseCodexChatGPTModelUnsupported(response)
		case accounts.ProviderKimi:
			modelUnsupported, inspectErr = responseKimiModelCapabilityFailure(response)
		}
		if inspectErr != nil {
			if t.logger != nil {
				t.logger.Warn("model capability response inspection failed", "agent", t.agent, "session", t.session, "account", accountID, "method", t.method, "path", t.path, "upstream", t.upstream, "error", inspectErr)
			}
			return response, nil
		}
		if t.provider == accounts.ProviderClaude && !modelUnsupported && t.server != nil &&
			t.server.claudeAuthMode(accounts.Account{ID: accountID}) != accounts.AuthModeAPIKey {
			// Anthropic refuses a non-Claude-Code client on a subscription
			// credential (claude_third_party.go, upstream #671). Every OAuth
			// account answers the same, and the account is fine, so neither
			// retry another OAuth account nor mark this one: move to an API
			// key or explain. Nothing here buys extra usage.
			thirdParty, thirdPartyErr := responseClaudeThirdPartyExtraUsage(response)
			if thirdPartyErr != nil {
				if t.logger != nil {
					t.logger.Warn("third-party extra-usage response inspection failed", "agent", t.agent, "session", t.session, "account", accountID, "method", t.method, "path", t.path, "upstream", t.upstream, "error", thirdPartyErr)
				}
				return response, nil
			}
			if thirdParty {
				claudeThirdPartyKeyOnly = true
				if a.budget != nil {
					a.budget.claudeThirdPartyKeyOnly.Store(true)
				}
				if attempt < maxAttempts {
					if next, ok := t.server.claudeAPIKeyRetryCandidate(req.Context(), t.poolModel, tried); ok && a.consume() {
						if nextReq, replayErr := a.replay(replayReq, &next); replayErr == nil {
							if t.logger != nil {
								t.logger.Warn("claude refused a third-party client on a subscription account; routing it to an API key",
									"agent", t.agent, "session", t.session, "from_account", accountID, "to_account", next.ID, "status", response.StatusCode)
							}
							if response.Body != nil {
								_ = response.Body.Close()
							}
							markTrafficRetryPath(attemptReq.Context(), "claude_third_party_api_key")
							// The subscription account cannot serve this client:
							// forced for the session (P8).
							noteLeave(accountID, accountSwitchEvidence{ModelUnsupported: true})
							accountID = next.ID
							accountCredential = next.CredentialIdentity()
							markTrafficAccount(attemptReq.Context(), accountID)
							tried[accountID] = struct{}{}
							if t.server.SchedulerRef != nil {
								t.server.SchedulerRef.NoteRouted(schedulerAccountProvider(t.provider), accountID)
							}
							quotaFailedOver = true
							failoverReason = accountMoveCredential
							attemptReq = nextReq
							continue
						}
					}
				}
				if t.logger != nil {
					t.logger.Warn("claude refused a third-party client on a subscription account and no API key can take it",
						"agent", t.agent, "session", t.session, "account", accountID, "status", response.StatusCode)
				}
				markTrafficErrorClass(attemptReq.Context(), "claude_third_party_extra_usage")
				return claudeThirdPartyExtraUsageResponse(response, attemptReq), nil
			}
		}
		usageLimited, exhausted, credentialFailure := false, false, false
		persistentAuthorizationDenial := claudeStreamDenial
		claudeCreditExhausted := claudeStreamCredit
		if !claudeCreditExhausted && !modelUnsupported && t.provider == accounts.ProviderClaude {
			claudeCreditExhausted, inspectErr = responseClaudeCreditExhausted(response)
			if inspectErr != nil {
				if t.logger != nil {
					t.logger.Warn("credit-balance response inspection failed", "agent", t.agent, "session", t.session, "account", accountID, "method", t.method, "path", t.path, "upstream", t.upstream, "error", inspectErr)
				}
				return response, nil
			}
		}
		if claudeCreditExhausted {
			// A spent API credit balance is quota exhaustion for that key,
			// reported as a 400 rather than a 429 (upstream #598).
			usageLimited, exhausted = true, true
		} else if !modelUnsupported {
			usageLimited, exhausted, credentialFailure, inspectErr = t.responseUsageLimited(response)
			if inspectErr != nil {
				if t.logger != nil {
					t.logger.Warn("usage-limit response inspection failed", "agent", t.agent, "session", t.session, "account", accountID, "method", t.method, "path", t.path, "upstream", t.upstream, "error", inspectErr)
				}
				return response, nil
			}
			if t.provider == accounts.ProviderCodex && usageLimited {
				t.logCodexUnusableResponse(response, accountID)
			}
			if t.provider == accounts.ProviderClaude && response.StatusCode == http.StatusForbidden {
				persistentAuthorizationDenial, inspectErr = responsePersistentAuthorizationDenial(response)
				if inspectErr != nil {
					if t.logger != nil {
						t.logger.Warn("persistent authorization response inspection failed", "agent", t.agent, "session", t.session, "account", accountID, "method", t.method, "path", t.path, "upstream", t.upstream, "error", inspectErr)
					}
					return response, nil
				}
			}
			if persistentAuthorizationDenial {
				// An OAuth entitlement the organization withdrew does not come
				// back by retrying (upstream #585).
				usageLimited, exhausted = true, true
			}
		}
		if credentialFailure && !modelUnsupported && t.server != nil && a.replayable() {
			// The account is well when its login was renewed while the turn was
			// on its way: the provider ends the old pass at once. The turn goes
			// out again there, where the chat's cache is.
			if renewed, ok := t.server.renewedUnder(req.Context(), t.provider, accountID, accountCredential); ok {
				if nextReq, replayErr := a.replay(replayReq, &renewed); replayErr == nil {
					if t.logger != nil {
						t.logger.Info("the login was renewed under a turn; it goes out again on the new one",
							"agent", t.agent, "session", t.session, "account", accountID, "status", response.StatusCode)
					}
					markTrafficRetryPath(attemptReq.Context(), "same_account_renewed_login")
					if response.Body != nil {
						_ = response.Body.Close()
					}
					accountCredential = renewed.CredentialIdentity()
					attemptReq = nextReq
					attempt-- // not a failover
					continue
				}
			}
		}
		if t.server != nil && t.provider == accounts.ProviderClaude && !modelUnsupported &&
			(response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) {
			// Record the credential this attempt used: a concurrent re-login
			// must not be marked dead by a late response. The body is decoded
			// first, so a compressed error envelope is still classified
			// (upstream #625's death ledger).
			deathCredential := accountCredential
			if current := a.current(); deathCredential == "" && current.ID == accountID {
				deathCredential = current.CredentialIdentity()
			}
			kind := t.server.noteClaudeCredentialResponse(
				accounts.Account{ID: accountID, Provider: t.provider, CredentialVersion: deathCredential},
				response.StatusCode, response.Header, decodedUpstreamBody(peekResponseBodyPrefix(response), response.Header),
				t.session, t.path,
			)
			if kind == agentclaude.CredentialDeathOrgOAuthDisallowed && !persistentAuthorizationDenial {
				persistentAuthorizationDenial = true
				usageLimited, exhausted = true, true
			}
		}
		// A healthy Claude account can return a non-quota 429 during a short
		// burst. Retry it on the same account a couple of times so a transient
		// throttle does not discard the session's warm prompt cache (upstream
		// #582, #645); only then fail over, for this request only.
		claudeTransient429 := t.provider == accounts.ProviderClaude && response.StatusCode == http.StatusTooManyRequests &&
			usageLimited && !exhausted && !credentialFailure && !modelUnsupported
		transientWait := claudeTransient429Backoff(claudeTransient429Retries)
		if claudeTransient429 {
			now := t.clock()
			if retryAt := retryAfterExpiry(response.Header, now); !retryAt.IsZero() {
				transientWait = max(transientWait, retryAt.Sub(now))
			}
		}
		if claudeTransient429 && !claudeTransient429Rerouted &&
			transientWait <= admissionPauseWaitMax &&
			claudeTransient429Retries < claudeTransient429MaxRetries && attempt < maxAttempts && a.consume() {
			markTrafficRetryPath(attemptReq.Context(), "same_account_transient_429")
			claudeTransient429Retries++
			if response.Body != nil {
				_ = response.Body.Close()
			}
			if sleepErr := t.sleepCtx(req.Context(), transientWait); sleepErr != nil {
				return nil, sleepErr
			}
			nextReq, replayErr := a.replay(replayReq, nil)
			if replayErr != nil {
				return nil, replayErr
			}
			// Preserve the current account's auth headers when replaying. The
			// session stays sticky; only the transient request is repeated.
			nextReq.Header = attemptReq.Header.Clone()
			attemptReq = nextReq
			attempt--
			continue
		}
		if !usageLimited && !modelUnsupported {
			if spilledFrom != "" {
				// Served off a busy sticky account: the session stays.
				return response, nil
			}
			commitReason := failoverReason
			if !quotaFailedOver && t.pendingMoveReason != "" {
				commitReason = t.pendingMoveReason
			}
			commitAttempt := attempt
			if claudeThirdPartyRedirected && commitAttempt < 2 {
				commitAttempt = 2
			}
			if err := t.commitSuccessfulFailover(response, commitAttempt, accountID, firstLeave, outerMoved, commitReason); err != nil {
				if response.Body != nil {
					_ = response.Body.Close()
				}
				return nil, err
			}
			return response, nil
		}
		exhaustionPool := selectacct.ModelKey(t.poolModel)
		if t.provider == accounts.ProviderCodex && usageLimited {
			// Codex usage_limit_reached exhausts the subscription account, not
			// only the model named by this request. Model compatibility errors
			// below remain scoped to the rejected model.
			exhaustionPool = ""
		}
		if _, keyedProvider := keyedProviderFor(t.provider); keyedProvider && exhausted {
			// Provider-plan and API-key quota errors apply to the credential,
			// regardless of which request model happened to observe them.
			exhaustionPool = ""
		}
		if claudeCreditExhausted {
			exhaustionPool = ""
		} else if t.provider == accounts.ProviderClaude {
			// Surface the genuine upstream rate-limit signal. The active retry
			// path consumes this 429 before the passive ModifyResponse capture
			// runs, so without logging here the real message would be invisible
			// whenever failover succeeds.
			t.logClaudeUnusableResponse(response, accountID)
			// Only poison the score on genuine quota exhaustion; a transient
			// "allowed"/"allowed_warning" 429 still fails over for this request.
			exhausted = claudeAccountExhaustedByResponseForPool(response.StatusCode, response.Header, t.poolModel)
			if response.StatusCode == http.StatusForbidden && !persistentAuthorizationDenial {
				// A plain Claude 403 is request-scoped unless its structured body
				// proves the organization entitlement denial.
				exhausted = false
			}
			if exhausted && claudeRejectionIsExplicitlyAccountWide(response.StatusCode, response.Header) {
				// Account-wide Claude windows apply across every model pool. The
				// direct retry path sees the headers before passive response
				// capture, so it must use the same scope as markAccountExhausted.
				exhaustionPool = ""
			}
		}
		// A Claude rejection by a model-pool window alone (Fable's weekly
		// bucket) leaves exhausted false -- the account still serves every
		// other model -- but it is a spent window for THIS model: forced
		// (classifyAccountSwitch's pool_exhausted row), so the replacement is
		// committed and the switch is ranked across every pool.
		poolRejected := t.provider == accounts.ProviderClaude && !exhausted &&
			claudeResponseRejected(response.Header) && claudeRejectionIsModelPoolScoped(response.Header)
		if (exhausted || poolRejected) && !credentialFailure && !modelUnsupported && t.server != nil && autoResetOn() {
			if wall, ok := autoResetWallOf(accounts.Account{ID: accountID, Provider: t.provider}, response, t.clock()); ok {
				// Real mode (§93.2): the turn waits here, before the marks and
				// the failover, for the claim. When the provider says it used
				// the reset and the reading after it shows the meter back, or
				// no reading could be taken (§99), it is sent again on the same
				// account (once: at a second wall the claim's latch forbids
				// another). Otherwise it goes on below exactly as it would
				// have.
				if t.autoResetWaitsInPlace(req) && a.replayable() {
					wall.decided = true
					considerCtx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), autoResetConsiderTimeout)
					claim := t.server.autoResetDecideAtTheWall(considerCtx, wall, autoResetTurnWaits)
					cancel()
					if result, answered := claim.waitFor(req.Context(), t.server.Lifecycle); answered && result.servesInPlace() {
						if current, own := t.server.autoResetOwnAccount(t.provider, accountID); own {
							if nextReq, replayErr := a.replay(replayReq, &current); replayErr == nil {
								if response.Body != nil {
									_ = response.Body.Close()
								}
								accountCredential = current.CredentialIdentity()
								attemptReq = nextReq
								// Not a failover: it spends no attempt and no budget.
								attempt--
								continue
							}
						}
					}
				}
				*walls = append(*walls, wall)
			}
		}
		leaveEvidence := accountSwitchEvidence{UsageLimited: usageLimited, Exhausted: exhausted, CredentialFailure: credentialFailure,
			PoolRejected: poolRejected, ModelUnsupported: modelUnsupported}
		// A spent credit balance walks the pool on the quota budget like a
		// confirmed quota 429 (upstream #560, #598). Upstream then answers
		// the give-up with its own pool-exhausted 503; here the pool's own
		// answer goes to the client (see the give-up returns below).
		quota429 := t.headerConfirmedClaudeQuota429(response) || claudeCreditExhausted
		var compatibilityNext accounts.Account
		var compatibilityPickErr error
		if modelUnsupported && t.server != nil {
			compatibilityNext, compatibilityPickErr = t.server.rerouteModelIncompatibility(
				req.Context(), t.provider, t.agent, t.session, t.userEmail, accountID, exhaustionPool, tried,
			)
		}
		if t.server != nil && claudeCreditExhausted {
			t.server.markClaudeCreditExhausted(accountID)
		} else if t.server != nil && persistentAuthorizationDenial && !modelUnsupported {
			t.server.markPersistentAuthorizationDenial(accounts.Account{
				ID: accountID, Provider: t.provider, CredentialVersion: accountCredential,
			})
		} else if t.server != nil && credentialFailure && !modelUnsupported {
			// Bind auth rejection to the exact credential identity captured for
			// this attempt. A concurrent key rotation must make this late response
			// harmless rather than cooking the repaired account generation.
			t.server.markAccountExhaustedCredentialForAccount(accounts.Account{
				ID: accountID, Provider: t.provider, CredentialVersion: accountCredential,
			})
		} else if t.server != nil && exhausted && !modelUnsupported {
			// Use the response's own reset time so the mark self-expires when the
			// window recovers. Codex responses lack these headers; their body
			// carries resets_in_seconds or a workspace-level reason instead, so
			// re-read the inspected prefix for the hold-out.
			t.server.markAccountExhaustedFromResponseBodyForAccount(accounts.Account{
				ID: accountID, Provider: t.provider, CredentialVersion: accountCredential,
			}, exhaustionPool, response.StatusCode, response.Header, peekResponseBodyPrefix(response))
		}
		if probeSent {
			// Refused, and re-marked above with the reset it named. Every
			// stage had declined before the probe went out.
			t.logClaudeFailoverExhausted(response, accountID, "recovery_probe_refused", attempt, maxAttempts, len(tried))
			return response, nil
		}
		if claudeTransient429 && claudeTransient429Rerouted {
			// One alternate is enough for a request-scoped throttle. Returning
			// here lets the client/upstream retry policy provide the next backoff
			// instead of fanning this burst through every account.
			if fallback, ok := t.fableFallbackResponse(response, accountID, "transient_throttle", claudeThirdPartyKeyOnly); ok {
				return fallback, nil
			}
			return response, nil
		}
		budgetExhausted := false
		if attempt < maxAttempts && t.server != nil {
			if quota429 {
				budgetExhausted = !a.consumeQuota()
			} else {
				budgetExhausted = !a.consume()
			}
		}
		if claudeThirdPartyKeyOnly && !claudeTransient429 && (attempt == maxAttempts || t.server == nil || budgetExhausted) {
			// Every API key this request may use is spent: the client needs the
			// third-party explanation, not the last key's own error.
			return claudeThirdPartyExtraUsageResponse(response, attemptReq), nil
		}
		if attempt == maxAttempts || t.server == nil || budgetExhausted {
			reason := "max_attempts"
			switch {
			case t.server == nil:
				reason = "no_server"
			case budgetExhausted:
				reason = "retry_budget"
			}
			if fallback, ok := t.fableFallbackResponse(response, accountID, reason, claudeThirdPartyKeyOnly); ok {
				return fallback, nil
			}
			t.logClaudeFailoverExhausted(response, accountID, reason, attempt, maxAttempts, len(tried))
			// The pool's own answer reaches the client (PATCHES §11, §44.4):
			// upstream's #560 replaces a Claude give-up with sr's own 503,
			// which Claude Code retries where it stops on Anthropic's
			// rejected 429 and shows the reset; not taken. A spent API-key
			// credit balance (upstream #598) is the exception: no fork rule
			// covers it, and Anthropic's billing 400 is no answer to give.
			if claudeCreditExhausted {
				if poolResponse, ok := t.claudeCreditPoolExhausted503(response, attemptReq); ok {
					return poolResponse, nil
				}
			}
			return response, nil
		}
		nextAccount, pickErr := compatibilityNext, compatibilityPickErr
		if !modelUnsupported && claudeThirdPartyKeyOnly {
			if next, ok := t.server.claudeAPIKeyRetryCandidate(req.Context(), t.poolModel, tried); ok {
				nextAccount = next
			} else {
				pickErr = errors.New("no untried Claude API-key account can take a third-party client")
			}
		} else if !modelUnsupported {
			nextAccount, pickErr = t.server.oauthRetryCandidate(req.Context(), t.provider, t.agent, t.session, t.userEmail, t.poolModel, tried, t.fableFallback != nil,
				classifyAccountSwitch(leaveEvidence).Kind != switchForced)
		}
		if pickErr != nil && !claudeThirdPartyKeyOnly {
			// Same last resort as the websocket path: a pool where every
			// account is cooked may still hold a rate-limit-reset credit that
			// buys one back. Gated, off by default.
			if revived, ok := t.server.redeemForFailover(req.Context(), t.provider, t.agent, t.session, t.userEmail, tried); ok {
				nextAccount, pickErr = revived, nil
			}
		}
		// Every forced switch -- a model the account cannot serve included
		// (compatibilityNext is its local replacement) -- is ranked across
		// every pool (P8, D7); only a transient one stays local. A key-only
		// request stays on this daemon's API keys.
		if pickErr == nil && !claudeThirdPartyKeyOnly {
			sw := classifyAccountSwitch(leaveEvidence)
			if fallback, ok := t.forcedSwitchToPeer(response, accountID, nextAccount, sw); ok {
				return fallback, nil
			}
		}
		if pickErr != nil {
			if t.logger != nil {
				t.logger.Warn("usage-limit retry has no alternate account", "agent", t.agent, "session", t.session, "account", accountID, "method", t.method, "path", t.path, "upstream", t.upstream, "error", pickErr)
			}
			if claudeThirdPartyKeyOnly && !claudeTransient429 {
				// A transient key throttle passes through as retryable below.
				return claudeThirdPartyExtraUsageResponse(response, attemptReq), nil
			}
			if fallback, ok := t.fableFallbackResponse(response, accountID, "no_alternate_account", claudeThirdPartyKeyOnly); ok {
				return fallback, nil
			}
			// Last, after every stage above declined (the Fable chain, Opus,
			// the peer pool): one probe of an account whose exhaustion mark
			// has lapsed but whose score still reads zero (upstream ddb8744,
			// narrowed; PATCHES section 44). It replaces only the 429 the
			// client would get here, and its answer is the turn's
			// (probeSent), so no stage runs twice.
			if !modelUnsupported && !claudeThirdPartyKeyOnly {
				if probe, ok := t.server.claimRecoveryProbeCandidate(req.Context(), t.provider, t.poolModel, tried); ok {
					nextAccount, pickErr, probeSent = probe, nil, true
				}
			}
		}
		if pickErr != nil {
			t.logClaudeFailoverExhausted(response, accountID, "no_alternate_account", attempt, maxAttempts, len(tried))
			// Every fallback stage and the probe declined: the pool's own
			// answer goes to the client, as above (not upstream #560's 503),
			// except for a spent API-key credit balance (#598).
			if claudeCreditExhausted {
				if poolResponse, ok := t.claudeCreditPoolExhausted503(response, attemptReq); ok {
					return poolResponse, nil
				}
			}
			return response, nil
		}
		nextReq, replayErr := a.replay(replayReq, &nextAccount)
		if replayErr != nil {
			if t.logger != nil {
				t.logger.Warn("usage-limit retry could not replay request body", "agent", t.agent, "session", t.session, "account", accountID, "method", t.method, "path", t.path, "upstream", t.upstream, "error", replayErr)
			}
			t.logClaudeFailoverExhausted(response, accountID, "replay_failed", attempt, maxAttempts, len(tried))
			return response, nil
		}
		if response.Body != nil {
			_ = response.Body.Close()
		}
		previousAccount := accountID
		markTrafficRetryPath(attemptReq.Context(), "account_failover")
		noteLeave(previousAccount, leaveEvidence)
		if claudeTransient429 {
			claudeTransient429Rerouted = true
			if a.budget != nil {
				a.budget.claudeTransient429Rerouted.Store(true)
			}
		}
		quotaFailedOver = true
		failoverReason = accountMoveUsageLimit
		if credentialFailure {
			failoverReason = accountMoveCredential
		} else if modelUnsupported {
			failoverReason = accountMoveModel
		}
		accountID = nextAccount.ID
		accountCredential = nextAccount.CredentialIdentity()
		markTrafficAccount(attemptReq.Context(), accountID)
		claudeTransient429Retries = 0
		tried[accountID] = struct{}{}
		if t.server != nil && t.server.SchedulerRef != nil {
			t.server.SchedulerRef.NoteRouted(schedulerAccountProvider(t.provider), accountID)
		}
		// replay rebuilt the upstream URL and auth for the replacement account.
		attemptReq = nextReq
		if t.logger != nil {
			t.logger.Warn("retrying replayable upstream request after usage limit", "agent", t.agent, "session", t.session, "previous_account", previousAccount, "account", accountID, "method", t.method, "path", t.path, "upstream", t.upstream, "attempt", attempt+1, "max_attempts", maxAttempts)
		}
	}
	addressed := accounts.Account{ID: accountID, Provider: t.provider, CredentialVersion: accountCredential}
	response, err := a.send(base, attemptReq, addressed)
	return tagFailoverLeave(tagRoutedResponseAccount(response, addressed), firstLeave), err
}

// retryWithoutSealedReasoning inspects a 400 and, when the upstream refused
// reasoning it cannot decrypt, rebuilds the request without those sealed items.
//
// handled reports whether the response was consumed here. stripped reports
// whether a retry request was produced; a rejection with nothing to strip is
// returned to the client untouched, because resending an identical body would
// only fail again.
func (t usageLimitRetryTransport) retryWithoutSealedReasoning(
	req *http.Request,
	attemptReq *http.Request,
	response *http.Response,
) (bool, *http.Request, bool) {
	errorBody, err := io.ReadAll(io.LimitReader(response.Body, azureCodexMaxErrorBodyBytes))
	_ = response.Body.Close()
	if err != nil {
		return false, nil, false
	}
	response.Body = io.NopCloser(bytes.NewReader(errorBody))
	if !azureCodexEncryptedContentRejected(errorBody) {
		return false, nil, false
	}
	body, ok := replayedBody(req.Context(), req.GetBody)
	if !ok {
		return false, nil, true
	}
	wireBody, err := body.Bytes()
	if err != nil {
		return false, nil, true
	}
	maxBytes := int64(replayablePostMaxBodyBytes)
	if t.server != nil && t.server.MaxBodyBytes > maxBytes {
		maxBytes = t.server.MaxBodyBytes
	}
	decoded, err := decodedJSONRequestBody(wireBody, attemptReq.Header.Get("Content-Encoding"), maxBytes)
	if err != nil {
		return false, nil, true
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(decoded, &payload) != nil || payload == nil {
		return false, nil, true
	}
	if !azureCodexStripEncryptedReasoning(payload) {
		return false, nil, true
	}
	rebuilt, err := json.Marshal(payload)
	if err != nil {
		return false, nil, true
	}
	if t.logger != nil {
		t.logger.Warn("upstream cannot decrypt reasoning from another provider; retrying without it",
			"agent", t.agent, "session", t.session, "account", t.account,
			"method", t.method, "path", t.path, "upstream", t.upstream)
	}
	retryReq := attemptReq.Clone(req.Context())
	turnBodiesFrom(req.Context()).keep(rebuilt).Attach(retryReq)
	// The rebuilt body is plain JSON whatever the client sent.
	retryReq.Header.Del("Content-Encoding")
	if response.Body != nil {
		_ = response.Body.Close()
	}
	return true, retryReq, true
}
