package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/providers"
)

// What tests call by a shorter name than the program does.

func withUsageHistoryClock(now func() time.Time) usageHistoryOption {
	return func(h *UsageHistory) { h.now = now }
}

func withUsageHistoryMaxBytes(limit int64) usageHistoryOption {
	return func(h *UsageHistory) { h.maxBytes = limit }
}

func (l *tokenUsageLRU[V]) len() int { return l.order.Len() }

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

// fableWindow is what the machines call the limit that Fable has for itself.
const fableWindow = "oauth-apps-weekly"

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

func (s Server) accountForSessionProvider(provider accounts.Provider, agentType, sessionID string, r *http.Request) (accounts.Account, string, string, error) {
	return s.accountForSessionProviderWithOptions(provider, agentType, sessionID, r, accountSelectionOptions{})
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

func (d *remotePoolDelegations) active(key string, now time.Time) bool {
	_, ok := d.lookup(key, now)
	return ok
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

// markRevoked records a revoked credential.
func (s *claudeCostStore) markRevoked(accountID, credentialIdentity string) {
	(&loginBook{kept: s}).refuse(accounts.Account{ID: accountID, Provider: accounts.ProviderClaude, CredentialVersion: credentialIdentity}, loginRefusal{Kind: loginRevoked})
}

func newAttemptBudget(retries int) *attemptBudget { return newAttemptBudgetWithQuota(retries, retries) }

func azureCodexBody(body []byte, deployment, cacheKey string) ([]byte, error) {
	payload, err := azureCodexPayload(body, deployment, cacheKey)
	if err != nil {
		return nil, err
	}
	return json.Marshal(payload)
}

func transcodeBedrock(w io.Writer, src io.Reader, logger *slog.Logger, source, region string) bedrockStreamResult {
	return transcodeBedrockToSSE(w, src, logger, source, region, time.Now(), "", 0)
}

// declaresNothing lets a test declare providers of its own, whatever ran before it in this process.
func declaresNothing(t *testing.T) {
	providers.ResetForTest()
	t.Cleanup(providers.ResetForTest)
}
