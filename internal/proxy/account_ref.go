package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	agentgrok "github.com/discordwell/subrouter/internal/agents/grok"
	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
	agentqwen "github.com/discordwell/subrouter/internal/agents/qwen"
)

type AccountRef struct {
	// sweepRotation advances once per usage/score sweep to rotate the spawn
	// order of fetch goroutines across sweeps.
	sweepRotation atomic.Uint64
	mu            sync.RWMutex
	installMu     sync.Mutex
	// publishGenerationForTest is immutable after AccountRef construction.
	// Production constructors leave it nil and always use the durable publisher.
	publishGenerationForTest           func(string) error
	afterTenantStoredRevalidateForTest func()
	beforeTenantStoredRemovalForTest   func()
	accounts                           []accounts.Account
	accountGeneration                  uint64
	credentialRevision                 uint64
	diskGeneration                     string
	store                              accounts.CodexStore
	claudeStore                        agentclaude.Store
	oauthSources                       []OAuthAccountSource
	client                             *http.Client
	qwenConsoleRoot                    string
	apiKeyUpstreams                    map[accounts.Provider]string

	renewalsMu sync.Mutex
	renewals   map[string]*renewal

	usageStatusMu        sync.Mutex
	usageStatusPersistMu sync.Mutex
	usageStatusCache     []AccountUsageStatus
	usageStatusAt        time.Time
	lastGoodUsage        map[string]usageStatusSnapshot
	// usageStatusSweep is non-nil while a live sweep is running; its done is
	// closed when it lands. Readers with a snapshot serve it rather than queue
	// behind the sweep; readers with none wait on it instead of starting a
	// second (UsageStatusesAvailable).
	usageStatusSweep *usageStatusSweep
	// usageStatusEpoch counts invalidations. A sweep that started before an
	// invalidation must not publish over it: its rows may predate the change
	// that invalidated them.
	usageStatusEpoch uint64

	usageWindowsMu       sync.Mutex
	usageWindows         map[string]usageWindowsEntry
	usageWindowsFlights  map[string]*usageWindowsFlight
	usageWindowsLatest   map[string]string
	usageWindowsFailures map[string]usageWindowsFailure
	claudeSupplemental   map[string]claudeSupplementalUsage
	// claudeQuotaProbeAt rate-limits forced Messages header probes used to
	// reverify a weekly-cooked account while its usage endpoint is throttled.
	// Guarded by usageWindowsMu and scoped to the credential identity.
	claudeQuotaProbeAt map[string]time.Time
	// claudeUsageScopeDenied holds credentials the Claude usage endpoint has
	// refused for lacking its scope (setup tokens). Guarded by usageWindowsMu.
	claudeUsageScopeDenied map[string]struct{}
	// claudeUsageScopeChecked holds credentials whose recorded scopes were
	// already read from the store, so the read happens once per credential.
	claudeUsageScopeChecked map[string]struct{}
	usageWindowsEpoch       uint64

	credFailMu sync.Mutex
	credFail   map[string]credFailure
	// loginEndWarned is the day (UTC) each Claude account's login was last
	// logged as ending soon.
	loginEndWarned sync.Map

	// Saved-reset claims (PATCHES §46): one claim at a time per account of either
	// provider (resetClaimLocks, guarded by claudeResetMu).
	claudeResetMu   sync.Mutex
	resetClaimLocks map[string]chan struct{}
	// claudeResetClaimSentAt is when each account's last claim POST went
	// out: no block read before it is gone by again (§46.7 review).
	claudeResetClaimSentAt map[string]time.Time
	// claudeResetStatuses are the saved resets of each Claude account as last
	// read, by account id (PATCHES §171.1).
	// claudeResetFallbackEvery > 0 turns the fallback read on: the daemon
	// sets it, tests that want it set it (EnableClaudeResetFallback).
	claudeResetStatuses      map[string]claudeResetStatusEntry
	claudeResetFallbackEvery time.Duration

	// resetAdvice holds the reset-credit spender's latest unexecuted
	// decisions (warn mode) by account ID, for /_subrouter/usage-status.
	resetAdviceMu sync.Mutex
	resetAdvice   map[string]ResetCreditAdvice

	// claudeCosts is the Claude cost store shared by every Server copy over
	// this ref (see claudeCostStore), so background sweeps can skip
	// credentials Anthropic has revoked whether or not Handler ran first.
	claudeCosts atomic.Pointer[claudeCostStore]
	// claudeHealthTracker keeps the Claude credential death ledger and
	// liveness probe schedule (claude_credential_health.go).
	claudeHealthTracker atomic.Pointer[claudeCredentialHealth]
	// loginHeard is Server.hearLogin, for what this ref's own reads and
	// renewals are told.
	loginHeard atomic.Pointer[func(accounts.Account, error, time.Time)]
	// claudeIdentityOnly is the identity-only pin (SetClaudeIdentityOnly):
	// that account is sent no paid Messages probe.
	claudeIdentityOnly atomic.Pointer[string]
	// pinOnly is this daemon's accounts that take pinned sessions only
	// (SetPinOnlyAccounts, PATCHES §98).
	pinOnly atomic.Pointer[map[string]bool]
	// admission is the admission gate shared by every Server copy over this
	// ref (see sharedAdmission): the private and the public listener each
	// build their handler from their own copy of Server, and one account's
	// concurrency limit and 429 pause must hold across both.
	admission      atomic.Pointer[admissionControl]
	activeSessions atomic.Pointer[ActiveSessions]
	// selfStartMemory is §90's sender memory (sharedSelfStarts): the
	// sender's loop writes it, and usage-status and the pool board read it.
	selfStartMemory atomic.Pointer[selfStarts]
	// heldResetMemory is §91.1's (sharedHeldResets): the Codex credit
	// expiry reader writes it, and usage-status reads it.
	heldResetMemory atomic.Pointer[heldResets]
	// usageHistory is §92.1's series and claim records (SetUsageHistory),
	// nil when SUBROUTER_USAGE_HISTORY=0.
	usageHistory *UsageHistory
	// autoResetMemory is §93's decision memory (sharedAutoResets): the wall,
	// the reading pass and the views read one.
	autoResetMemory atomic.Pointer[autoResets]
	// resetNeedMemory is §96's memory of each meter's need
	// (sharedResetNeeds): burn.json, §94's decision and §95's choice read one.
	resetNeedMemory atomic.Pointer[resetNeeds]
	// claimedResetMemory is §102.1's memory of each account's last landed
	// claim (sharedClaimedResets) until readings replace what it told.
	claimedResetMemory atomic.Pointer[claimedResets]
}

// sharedAdmission returns the ref's admission gate, creating it on first use.
// Handler and PublicHandler normalize separate Server copies; a gate created
// per copy doubled every account's limit and hid one listener's 429 pause from
// the other (the fork's public listener carries peer-forwarded turns).
func (r *AccountRef) sharedAdmission() *admissionControl {
	if r == nil {
		return newAdmissionControl()
	}
	if control := r.admission.Load(); control != nil {
		return control
	}
	r.admission.CompareAndSwap(nil, newAdmissionControl())
	return r.admission.Load()
}

func (r *AccountRef) sharedActiveSessions() *ActiveSessions {
	if r == nil {
		return NewActiveSessions()
	}
	if active := r.activeSessions.Load(); active != nil {
		return active
	}
	r.activeSessions.CompareAndSwap(nil, NewActiveSessions())
	return r.activeSessions.Load()
}

// configureAPIKeyUpstreams binds status probes to the same effective
// endpoints as inference routing. It is called while Handler is assembled,
// before requests can observe the AccountRef.
func (r *AccountRef) configureAPIKeyUpstreams(server Server) {
	if r == nil {
		return
	}
	upstreams := make(map[accounts.Provider]string)
	for _, entry := range keyedProviders() {
		if entry.Upstream == nil {
			continue
		}
		if upstream := entry.Upstream(server, accounts.AuthModeAPIKey); upstream != nil {
			upstreams[entry.Provider] = upstream.String()
		}
	}
	r.mu.Lock()
	r.apiKeyUpstreams = upstreams
	r.mu.Unlock()
}

func (r *AccountRef) apiKeyUpstream(provider accounts.Provider) string {
	if r == nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.apiKeyUpstreams[provider]
}

// OAuthAccountSource is one provider's OAuth credential store. Claude and
// Codex predate it and keep their bespoke wiring; every OAuth provider added
// since (Kimi, Grok) plugs in here instead of growing another
// hardcoded branch in Refresh and loadAccountRefAccounts.
type OAuthAccountSource interface {
	Provider() accounts.Provider
	ListAccounts(ctx context.Context) ([]accounts.Account, error)
	RefreshAccount(ctx context.Context, client *http.Client, account accounts.Account) (accounts.Account, error)
}

// OAuthUsageSource is an OAuth provider whose subscription service publishes
// quota windows. Keeping this optional means credential-only providers still
// participate in routing without pretending that an unavailable quota API
// exists.
type OAuthUsageSource interface {
	OAuthAccountSource
	FetchUsage(ctx context.Context, client *http.Client, account accounts.Account) (planType string, windows []accounts.UsageWindow, err error)
}

func (r *AccountRef) credentialSnapshot(provider accounts.Provider, id string) accounts.Account {
	if r != nil {
		r.mu.RLock()
		defer r.mu.RUnlock()
		for _, candidate := range r.accounts {
			if sameCredentialProvider(candidate.Provider, provider) && candidate.ID == id {
				return candidate
			}
		}
	}
	return accounts.Account{ID: id, Provider: provider, AuthMode: accounts.AuthModeOAuth}
}

// ResolvedAccount returns a refreshed, token-bearing OAuth account for the
// given name in full (accounts.FindStoredByName), refreshing the stored token if
// it has expired. The bool is false (with no error) when no record has that name. It is the
// single path the rate-limit-reset handler uses to get a live credential for a
// server-owned account without going through the usage-status sweep.
func (r *AccountRef) ResolvedAccount(ctx context.Context, name string) (accounts.Account, bool, error) {
	if r == nil {
		return accounts.Account{}, false, fmt.Errorf("account store not configured")
	}
	matched, found, err := r.store.FindStoredByName(name)
	if err != nil || !found {
		return accounts.Account{}, false, err
	}
	if matched.IsAPIKey() {
		return accounts.Account{}, false, fmt.Errorf("account %s is an API-key account", name)
	}
	refreshed, _, err := r.store.RefreshStoredIfExpired(ctx, r.client, matched)
	if err != nil {
		return accounts.Account{}, false, err
	}
	account, ok := refreshed.Account(refreshed.SourcePath(r.store))
	if !ok {
		return accounts.Account{}, false, fmt.Errorf("account %s has no access token", name)
	}
	r.replace(account)
	return account, true, nil
}

// NewAccountRef creates an account reference and restores durable usage state
// before serving status or routing requests.
func NewAccountRef(store accounts.CodexStore, initial []accounts.Account, client *http.Client) *AccountRef {
	claudeStore := agentclaude.DefaultStore()
	ref := &AccountRef{
		accounts:        append([]accounts.Account(nil), initial...),
		store:           store,
		claudeStore:     claudeStore,
		client:          client,
		qwenConsoleRoot: agentqwen.ConsoleRootForStore(store),
	}
	transactionLock, err := lockAccountImportTransaction(context.Background(), store.StoreDir())
	if err != nil {
		ref.restoreUsageStatusSnapshot()
		ref.restoreUsageThrottleState()
		return ref
	}
	defer transactionLock.Close()
	diskGeneration, err := readAccountDiskGeneration(store.StoreDir())
	if err != nil {
		ref.restoreUsageStatusSnapshot()
		ref.restoreUsageThrottleState()
		return ref
	}
	// A generation marker means an HTTP import has occurred. Reload while the
	// transaction lock is held instead of pairing a caller's pre-lock snapshot
	// with the post-import marker. Legacy stores without a marker retain the
	// supplied snapshot for test and compatibility callers.
	if diskGeneration != "" {
		if loaded, loadErr := loadAccountRefAccounts(store, claudeStore, nil); loadErr == nil {
			ref.accounts = loaded
			ref.diskGeneration = diskGeneration
		}
		ref.restoreUsageStatusSnapshot()
		ref.restoreUsageThrottleState()
		return ref
	}
	ref.diskGeneration = diskGeneration
	ref.restoreUsageStatusSnapshot()
	ref.restoreUsageThrottleState()
	return ref
}

// OpenAccountRef loads accounts and their disk generation under the same
// cross-process transaction lock. Production callers use this constructor so
// worker startup can never make a stale snapshot look current.
func OpenAccountRef(store accounts.CodexStore, claudeStore agentclaude.Store, client *http.Client) (*AccountRef, error) {
	return OpenAccountRefWithSources(context.Background(), store, claudeStore, client, nil)
}

// OpenAccountRefWithSources loads one account snapshot, with the OAuth account
// sources of every provider beyond Codex and Claude, while honoring cancellation
// if another process is currently committing an import transaction.
func OpenAccountRefWithSources(ctx context.Context, store accounts.CodexStore, claudeStore agentclaude.Store, client *http.Client, sources []OAuthAccountSource) (*AccountRef, error) {
	configuredSources := append([]OAuthAccountSource(nil), sources...)
	refreshTransaction := func(ctx context.Context, refresh func() error) error {
		return withAccountDiskTransaction(ctx, store, refresh)
	}
	for i, source := range configuredSources {
		switch store := source.(type) {
		case agentkimi.Store:
			store = store.ForServing()
			store.RefreshTransaction = refreshTransaction
			configuredSources[i] = store
		case *agentkimi.Store:
			if store != nil {
				clone := store.ForServing()
				clone.RefreshTransaction = refreshTransaction
				configuredSources[i] = &clone
			}
		case agentgrok.Store:
			store.RefreshTransaction = refreshTransaction
			configuredSources[i] = store
		case *agentgrok.Store:
			if store != nil {
				clone := *store
				clone.RefreshTransaction = refreshTransaction
				configuredSources[i] = &clone
			}
		}
	}
	transactionLock, err := lockAccountImportTransaction(ctx, store.StoreDir())
	if err != nil {
		return nil, err
	}
	defer transactionLock.Close()
	_, rollbackErr := reconcileCompletedAccountRollback(ctx, store, advanceAccountDiskGeneration)
	if rollbackErr != nil && !errors.Is(rollbackErr, errAccountRollbackIncomplete) {
		return nil, rollbackErr
	}
	if rollbackErr == nil {
		// The account journal covers published mutations. A process can also die
		// after Claude credential directories are staged but before the registry
		// changes; reconcile that pre-commit window from registry authority before
		// loading any routable account snapshot.
		if err := claudeStore.ReconcileProfileInstanceStagesContext(ctx); err != nil && claudeStore.ProfileListError() == nil {
			// It is about one account, and the others are served.
			slog.Warn("a Claude account's removal was cut short and stays unfinished", "removal", err)
		}
		qwenRoot := agentqwen.ConsoleRootForStore(store)
		if err := agentqwen.ReconcileConsoleCredentialRemovalsIn(qwenRoot, func(accountID string) (bool, error) {
			_, found, err := store.FindStored(accountID)
			return found, err
		}); err != nil {
			slog.Warn("the removal of a Qwen console login was cut short and stays unfinished", "removal", err)
		}
	}
	rollbackActive := rollbackErr != nil
	if !rollbackActive {
		recoverPendingCodexAttestations(store)
	}
	rollbackActive, err = accountRollbackActive(store.StoreDir())
	if err != nil {
		return nil, err
	}
	var loaded []accounts.Account
	if !rollbackActive {
		loaded, err = loadAccountRefAccounts(store, claudeStore, configuredSources)
		if err != nil {
			return nil, err
		}
	}
	diskGeneration, err := readAccountDiskGeneration(store.StoreDir())
	if err != nil {
		return nil, err
	}
	ref := &AccountRef{
		accounts:        loaded,
		diskGeneration:  diskGeneration,
		store:           store,
		claudeStore:     claudeStore,
		oauthSources:    configuredSources,
		client:          client,
		qwenConsoleRoot: agentqwen.ConsoleRootForStore(store),
	}
	ref.restoreUsageStatusSnapshot()
	ref.restoreUsageThrottleState()
	return ref, nil
}

func loadAccountRefAccounts(store accounts.CodexStore, claudeStore agentclaude.Store, sources []OAuthAccountSource) ([]accounts.Account, error) {
	return loadAccountRefAccountsKeeping(store, claudeStore, sources, nil)
}

// loadAccountRefAccountsKeeping is loadAccountRefAccounts for a reload: a
// Claude profile whose credential read reached no verdict keeps its entry
// from previous rather than dropping out of the pool, where it would read as
// removed and send every session pinned to it to a fresh pick
// (agentclaude.ErrCredentialUnchecked, ListAccountsKeeping).
//
// The keeper is passed even when previous is empty -- the daemon's first
// listing, from OpenAccountRefWithSources at startup -- because a nil keeper
// is ListAccounts, which drops the profile. A deploy restart under load is
// exactly when a first read gets no answer, and the sessions the restart
// restores with pins to that profile then moved for good (probed: startup
// pool [b], the warm session's next turn committed to b). With a keeper, the
// profile is listed without a credential until a read answers.
func loadAccountRefAccountsKeeping(store accounts.CodexStore, claudeStore agentclaude.Store, sources []OAuthAccountSource, previous []accounts.Account) ([]accounts.Account, error) {
	loaded, err := store.List()
	if err != nil {
		return nil, err
	}
	for _, record := range store.Unreadable() {
		slog.Error("a login cannot be read, so its account is out and the others are served", "do", "add the account again; the old file is kept beside the new one", "path", record.Path, "error", record)
	}
	keep := func(id string) (accounts.Account, bool) {
		for _, account := range previous {
			if account.Provider == accounts.ProviderClaude && account.ID == id {
				return account, true
			}
		}
		return accounts.Account{}, false
	}
	claudeAccounts, err := claudeStore.ListAccountsKeeping(context.Background(), keep)
	if err != nil {
		// Which there are cannot be read. None of them is gone for that, and a
		// turn is told why they do not serve (Profile).
		for _, account := range previous {
			if account.Provider == accounts.ProviderClaude && account.AuthMode == accounts.AuthModeOAuth {
				claudeAccounts = append(claudeAccounts, account)
			}
		}
	}
	loaded = append(loaded, claudeAccounts...)
	for _, source := range sources {
		sourceAccounts, err := source.ListAccounts(context.Background())
		loaded = append(loaded, sourceAccounts...)
		if err != nil {
			slog.Warn("OAuth account source unavailable; keeping other accounts", "provider", source.Provider(), "error", err)
			continue
		}
	}
	return loaded, nil
}

func (r *AccountRef) All() []accounts.Account {
	accounts, _ := r.Snapshot()
	return accounts
}

func (r *AccountRef) Snapshot() ([]accounts.Account, uint64) {
	if r == nil {
		return nil, 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]accounts.Account(nil), r.accounts...), r.accountGeneration
}

func (r *AccountRef) CredentialSnapshot() ([]accounts.Account, uint64, uint64) {
	if r == nil {
		return nil, 0, 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]accounts.Account(nil), r.accounts...), r.accountGeneration, r.credentialRevision
}

func (r *AccountRef) Generation() uint64 {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.accountGeneration
}

func (r *AccountRef) Reload() ([]accounts.Account, error) {
	loaded, _, err := r.ReloadSnapshot()
	return loaded, err
}

func (r *AccountRef) ReloadSnapshot() ([]accounts.Account, uint64, error) {
	if r == nil {
		return nil, 0, nil
	}
	rollbackActive, err := accountRollbackActive(r.store.StoreDir())
	if err != nil {
		return nil, 0, err
	}
	var loaded []accounts.Account
	if !rollbackActive {
		previous, _ := r.Snapshot()
		loaded, err = loadAccountRefAccountsKeeping(r.store, r.claudeStore, r.oauthSources, previous)
		if err != nil {
			return nil, 0, err
		}
	}
	diskGeneration, err := readAccountDiskGeneration(r.store.StoreDir())
	if err != nil {
		return nil, 0, err
	}
	r.mu.Lock()
	previous := append([]accounts.Account(nil), r.accounts...)
	r.accounts = append([]accounts.Account(nil), loaded...)
	r.accountGeneration++
	r.credentialRevision++
	r.diskGeneration = diskGeneration
	generation := r.accountGeneration
	out := append([]accounts.Account(nil), loaded...)
	r.mu.Unlock()
	r.invalidateReplacedAccountUsage(previous, loaded)
	r.invalidateUsageStatusSnapshotPersistence()
	return out, generation, nil
}

func (r *AccountRef) replace(account accounts.Account) {
	var previous accounts.Account
	var credentialChanged bool
	r.mu.Lock()
	if i := accountIndex(r.accounts, account.ID, func(candidate accounts.Account) bool {
		return sameProvider(candidate.Provider, account.Provider)
	}); i >= 0 {
		previous = r.accounts[i]
		if r.accounts[i].CredentialIdentity() != account.CredentialIdentity() {
			r.credentialRevision++
			credentialChanged = true
		}
		r.accounts[i] = account
	} else {
		r.accounts = append(r.accounts, account)
		r.credentialRevision++
	}
	if credentialChanged {
		// A normal in-place OAuth refresh rotates the access token (and often
		// the refresh grant) while keeping the same logical account. Preserve
		// its measured quota and telemetry cooldown until ReloadSnapshot can
		// explicitly invalidate a genuinely replaced login.
		r.migrateUsageCredentialState(previous, account)
	}
	r.mu.Unlock()
	if account.RenewedFrom != "" {
		r.keepClaudeResetBlocks(account)
	}
}
