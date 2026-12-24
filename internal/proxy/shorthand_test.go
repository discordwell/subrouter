package proxy

import (
	"context"
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// What tests call by a shorter name than the program does.

func withUsageHistoryClock(now func() time.Time) usageHistoryOption {
	return func(h *UsageHistory) { h.now = now }
}

func withUsageHistoryMaxBytes(limit int64) usageHistoryOption {
	return func(h *UsageHistory) { h.maxBytes = limit }
}

// segments splits one meter's points into segments.
func (h *UsageHistory) segments(provider, account, meter string) []usageSegment {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var points []usageMeterReading
	if series := h.series[usageSeriesKey{provider, account, meter}]; series != nil {
		points = append(points, series.points...)
	}
	var claims []int64
	for _, list := range [][]usageClaim{h.claims, h.pending} {
		for _, claim := range list {
			if claim.Provider == provider && claim.Account == account && !claim.Failed {
				claims = append(claims, claim.At)
			}
		}
	}
	return usageSegments(points, claims)
}

func (l *tokenUsageLRU[V]) len() int { return l.order.Len() }

func tokenUsageFromWebSocketMessage(body []byte) (usage tokenUsage, model string, ok bool, terminal bool) {
	usage, model, _, ok, terminal = tokenUsageTurnFromWebSocketMessage(body)
	return usage, model, ok, terminal
}

// WithTokenUsageClock sets the recorder's clock, including for the
// compaction the constructor runs.
func WithTokenUsageClock(now func() time.Time) TokenUsageRecorderOption {
	return func(t *TokenUsageRecorder) {
		if now != nil {
			t.now = now
		}
	}
}

func (r *AccountRef) FetchUsageWindowsCached(ctx context.Context, client *http.Client, account accounts.Account) ([]accounts.UsageWindow, bool, error) {
	windows, fresh, _, _, err := r.fetchUsageWindowsCachedReason(ctx, client, account)
	return windows, fresh, err
}

func (r *AccountRef) FetchUsageWindowsCachedWithObservation(ctx context.Context, client *http.Client, account accounts.Account) ([]accounts.UsageWindow, bool, time.Time, bool, error) {
	read := r.readUsageWindowsCached(ctx, client, account)
	return read.windows, read.fresh, read.measuredAt, read.throttled, read.err
}

func (r *AccountRef) fetchAccountUsageWindowsLive(ctx context.Context, client *http.Client, account accounts.Account) ([]accounts.UsageWindow, error) {
	windows, _, _, err := r.fetchAccountUsageLive(ctx, client, account)
	return windows, err
}

func OpenAccountRefContext(ctx context.Context, store accounts.CodexStore, claudeStore agentclaude.Store, client *http.Client) (*AccountRef, error) {
	return OpenAccountRefWithSources(ctx, store, claudeStore, client, nil)
}

func (r *AccountRef) UsageStatusesFresh(ctx context.Context) []AccountUsageStatus {
	out, _ := r.UsageStatusesFreshAvailable(ctx)
	return out
}

// InvalidateUsageWindowsCache drops cached quota windows, including model
// supplements, while retaining the normal background 429 failure cache.
func (r *AccountRef) InvalidateUsageWindowsCache() {
	if r == nil {
		return
	}
	r.usageWindowsMu.Lock()
	r.usageWindows = nil
	r.usageWindowsLatest = nil
	r.claudeSupplemental = nil
	// A manual status/cache refresh must not defeat the provider's explicit
	// usage-endpoint Retry-After. The throttle cache is keyed by credential
	// identity, so re-login with a new token bypasses the old deadline.
	r.usageWindowsEpoch++
	r.usageWindowsMu.Unlock()
}

func (s Server) updateSchedulerFromUsageStatuses(statuses []AccountUsageStatus) {
	s.updateSchedulerFromUsageStatusesContext(context.Background(), statuses)
}

func codexWebSocketRequestModel(body []byte) string {
	model, _ := codexWebSocketRequestModelEvent(body)
	return model
}

func (s Server) markAccountExhaustedFromResponse(provider accounts.Provider, accountID, poolKey string, status int, header http.Header) {
	s.markAccountExhaustedFromResponseForAccount(
		s.AccountRef.credentialSnapshot(provider, accountID), poolKey, status, header,
	)
}

func (s Server) captureResponseBody(response *http.Response, clientCtx context.Context, agentType, sessionID, accountID string, provider accounts.Provider, poolModel, compatibilityModel, path string) {
	s.captureResponseBodyForAccount(
		response, clientCtx, agentType, sessionID,
		s.AccountRef.credentialSnapshot(provider, accountID),
		poolModel, compatibilityModel, path,
	)
}

func (s Server) captureResponseBodyForAccount(response *http.Response, clientCtx context.Context, agentType, sessionID string, account accounts.Account, poolModel, compatibilityModel, path string) {
	s.captureResponseBodyForRequest(response, clientCtx, "", agentType, sessionID, account, poolModel, compatibilityModel, path)
}

func (s Server) accountForSessionProvider(provider accounts.Provider, agentType, sessionID string, r *http.Request) (accounts.Account, string, string, routingCapacity, error) {
	return s.accountForSessionProviderWithOptions(provider, agentType, sessionID, r, accountSelectionOptions{})
}

func (s Server) reuseStickyAssignment(agentType, sessionID string, account accounts.Account, scheduler selectacct.Scheduler, availableAccounts []accounts.Account) bool {
	return s.reuseStickyAssignmentAcross(agentType, sessionID, account, scheduler, availableAccounts, nil)
}

// markRevoked records a revoked credential the first time it is seen.
func (s *claudeCostStore) markRevoked(accountID, credentialIdentity string) time.Time {
	state, _ := s.markDead(accountID, credentialIdentity, claudeRevokedState{Kind: agentclaude.CredentialDeathRevoked})
	return state.FirstSeen
}

func (a *admissionControl) acquire(ctx context.Context, key admissionKey) (*admissionLease, error) {
	return a.acquireFor(ctx, key, admissionSessionKey{})
}

func (a *admissionControl) pause(key admissionKey, until time.Time) {
	a.pauseWithRecovery(key, until, false)
}

// waiting reports how many callers are parked on a fetch another caller is
// running.
func (s *singleFlight) waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	waiters := 0
	for _, call := range s.calls {
		waiters += call.waiters
	}
	return waiters
}

func (d *remotePoolDelegations) load(path string, now time.Time) {
	d.loadFor(path, now, "")
}

func (d *remotePoolDelegations) active(key string, now time.Time) bool {
	_, ok := d.lookup(key, now)
	return ok
}

func (d *remotePoolDelegations) claim(key string, now time.Time, ttl time.Duration, peer string) uint64 {
	return d.claimTarget(key, now, ttl, peer, "")
}

// DelegatedTo reports where a session is currently being served, if it has been
// handed to the peer.
func (p *RemotePool) DelegatedTo(key string) (remotePoolDelegation, bool) {
	if p == nil {
		return remotePoolDelegation{}, false
	}
	return p.delegations.lookup(key, time.Now())
}

// remotePoolEligible gates the single-peer entry points: forwarding allowed for
// this request and the first peer usable for this caller. The N-peer paths ask
// the two halves separately (peerForwardingAllowed, peerUsable), because one
// peer being down or closed to a caller says nothing about the others.
func (s Server) remotePoolEligible(r *http.Request) bool {
	return s.peerForwardingAllowed(r) && s.peerUsable(s.firstPeer(), r)
}

// remotePoolForward sends one request to the peer and returns its response with
// the body UNREAD, so callers can stream it.
//
// Returning an unread body is what makes streaming work for free: every
// re-dispatch decision upstream inspects status and headers only, and
// ReverseProxy writes nothing to the client until RoundTrip returns for good.
// clientPath and rawQuery MUST be the path the CLIENT sent, not
// proxyRequest.URL.Path. By the time the transport-level stage runs, the handler
// has already rewritten the path for the chosen provider via pathForUpstream.
// For Claude that rewrite is identity so the distinction is invisible; for Codex
// it is not -- a client's /backend-api/wham/tasks has become /wham/tasks, and
// forwarding that makes the peer re-resolve it to backend-api/codex/wham/tasks,
// a different endpoint. The peer must see exactly what the client sent so it can
// run its own upstreamForRequest/pathForUpstream against its own account.
// hold=false forwards one turn without creating or refreshing the session's
// hold: the session stays bound where it was (remotePoolHoldNone).
func (s Server) remotePoolForward(r *http.Request, agentType, sessionID, clientPath, rawQuery string, body *session.Body, hold bool) (*http.Response, bool) {
	mode := remotePoolHoldNone
	if hold {
		mode = remotePoolHoldSet
	}
	return s.remotePoolForwardMode(r, agentType, sessionID, clientPath, rawQuery, body, mode)
}

// remotePoolForwardMode is remotePoolForward with an explicit hold mode.
func (s Server) remotePoolForwardMode(r *http.Request, agentType, sessionID, clientPath, rawQuery string, body *session.Body, mode remotePoolHoldMode) (*http.Response, bool) {
	out := s.forwardToPeer(s.firstPeer(), r, agentType, sessionID, clientPath, rawQuery, body, mode, "")
	return out.Resp, out.Served
}

// serveRemotePoolFallthrough is the handler-level entry point: local selection
// could not produce an account at all.
//
// This is the primary path. The retry transport is only installed once an
// account has been selected, so a pool with nothing usable never reaches the
// transport-level stage.
func (s Server) serveRemotePoolFallthrough(w http.ResponseWriter, r *http.Request, agentType, sessionID string) bool {
	return s.serveRemotePool(w, r, agentType, sessionID, remotePoolHoldSet)
}

// serveRemotePool serves this request UNTARGETED from the first peer, doing to
// the session's hold only what mode allows (see remotePoolHoldMode). The
// handler itself now goes through serveAcrossPeers / serveHeldTurn, which rank
// and target; this stays as the single-peer primitive they share.
func (s Server) serveRemotePool(w http.ResponseWriter, r *http.Request, agentType, sessionID string, mode remotePoolHoldMode) bool {
	if !s.remotePoolEligible(r) {
		return false
	}
	body, ok := replayableForwardBody(r)
	if !ok {
		return false
	}
	return s.serveOnePeerAttempt(w, r, s.firstPeer(), agentType, sessionID, body, mode, "").Served
}

// serveRemotePoolWebSocket forwards a websocket upgrade UNTARGETED to the first
// peer; see serveWebSocketToPeer.
func (s Server) serveRemotePoolWebSocket(w http.ResponseWriter, r *http.Request, agentType, sessionID string, mode remotePoolHoldMode) bool {
	return s.serveWebSocketToPeer(w, r, s.firstPeer(), agentType, sessionID, mode, "").Served
}

// principal identifies who to charge, and never returns the raw bearer: the
// first of ratePrincipals.
func ratePrincipal(r *http.Request) (key, kind string) {
	principals := ratePrincipals(r)
	return principals[0].key, principals[0].kind
}

func codexUsageLimitExpiry(body []byte, now time.Time) (time.Time, bool) {
	until, _, ok := codexUsageLimitHold(body, now)
	return until, ok
}

func (r *AccountRef) cachedClaudeSupplemental(account accounts.Account, now time.Time) ([]accounts.UsageWindow, bool) {
	windows, _, ok := r.cachedClaudeSupplementalWithObservation(account, now)
	return windows, ok
}

func (s Server) claudeOpusSubstituteResponse(r *http.Request, agentType, sessionID, userEmail, fableAccountID, reason string) (*http.Response, bool) {
	return s.claudeOpusSubstituteResponseAcross(r, agentType, sessionID, userEmail, fableAccountID, fableAccountID, reason, nil)
}

// closed reports whether key's bucket has so many requests waiting (the
// closed queue) that its account should take no new session.
func (a *admissionControl) closed(key admissionKey) bool {
	if a == nil || key.account == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closedLocked(a.buckets[key])
}

func setAccountRollbackActive(storeDir string) error {
	if _, found, err := readAccountRollbackJournal(storeDir); err != nil || found {
		return err
	}
	return writeAccountRollbackJournal(storeDir, accountRollbackJournal{
		Version:  accountRollbackJournalVersion,
		Target:   accountRollbackTargetGeneric,
		Progress: accountRollbackPrepared,
	})
}
