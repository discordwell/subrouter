package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

func (s Server) updateSchedulerFromUsageStatusesContext(ctx context.Context, statuses []AccountUsageStatus) {
	scoreRevision := uint64(0)
	if s.SchedulerRef != nil {
		scoreRevision = s.SchedulerRef.ScoreRevision()
	}
	s.updateSchedulerFromUsageStatusesAtScoreRevision(ctx, statuses, scoreRevision)
}

func (s Server) updateSchedulerFromUsageStatusesAtScoreRevision(
	ctx context.Context,
	statuses []AccountUsageStatus,
	scoreRevision uint64,
) {
	if s.SchedulerRef == nil {
		return
	}
	allAccounts, accountGeneration := s.accountListSnapshotContext(ctx)
	available := oauthAccounts(allAccounts)
	if len(available) == 0 {
		return
	}
	current := s.Scheduler
	if s.SchedulerRef != nil {
		current = s.SchedulerRef.RefreshSeed()
	}
	scores := make([]selectacct.Score, 0, len(available))
	scoreByID := make(map[string]int, len(available))
	for _, account := range available {
		scoreProvider := schedulerAccountProvider(account.Provider)
		seed := current.ScoreFor(scoreProvider, account.ID)
		seed.AccountID = account.ID
		seed.Provider = scoreProvider
		seed.Fresh = false
		scoreByID[selectacct.ScoreKey(scoreProvider, account.ID)] = len(scores)
		scores = append(scores, seed)
	}
	now := time.Now()
	scored := 0
	for _, status := range statuses {
		if !status.UsageFresh || status.AuthMode != accounts.AuthModeOAuth || len(status.Windows) == 0 {
			continue
		}
		statusProvider := schedulerAccountProvider(status.Provider)
		if s.AccountRef.claimedBefore(accounts.Account{ID: status.ID, Provider: accountProviderFor(status.Provider)}, status.UsageMeasuredAt) {
			// Read before the account's last landed claim: its hold and the
			// meters the claim gave back are what the claim left (§102.1).
			continue
		}
		if idx, ok := scoreByID[selectacct.ScoreKey(statusProvider, status.ID)]; ok {
			next := scoreFromUsageWindows(statusProvider, status.ID, status.Windows)
			next.Fresh = true
			// The row may be a 30 s-old cached sweep, over windows up to
			// usageWindowsTTL older still: stamped Fresh, but not evidence
			// against a 429 that landed since (PATCHES.md §29).
			next.MeasuredAt = status.UsageMeasuredAt
			// The row's saved reset came off the same read as its windows;
			// scores[idx] is still the seed (PATCHES §56).
			next.ResetHeldUntil = resetHeldUntil(status.ComplimentaryReset, scores[idx], now)
			scores[idx] = next
			scored++
		}
	}
	if scored == 0 {
		return
	}
	scheduler := selectacct.NewScheduler(scores)
	if s.Sessions != nil {
		scheduler = scheduler.WithSessionCounts(SchedulerSessionCounts(s.Sessions))
	}
	// Published as a republication, not as the scheduled refresh. This runs on
	// every usage-status and pool.json read -- including a peer daemon's 10 s
	// capacity probe on the public listener -- mostly from the 30 s sweep
	// cache, and it does not clear the live debits. Through Set it stamped the
	// refresh clock and cancelled any refresh in flight, so a reader faster
	// than UsageScoreTTL starved refreshUsageScoresIfStale, the one thing that
	// clears the debits, and our own accounts drifted below the new-session
	// gate. See PublishWithoutRefreshForAccountGenerationAtScoreRevision.
	s.SchedulerRef.PublishWithoutRefreshForAccountGenerationAtScoreRevision(scheduler, accountGeneration, scoreRevision)
}

// ScoreOAuthAccounts is the provider-aware scoring sweep for callers outside
// this package (serve's startup fetch, the sr auto-switch loop). It resolves
// the ScoreAccounts test hook exactly the way the internal reload paths do, so
// wiring a sweep through it is behaviorally identical to the serving path.
// This — not a provider-blind reimplementation — is the scoring entry point:
// the retired codex-shaped sweep in cmd/subrouter fetched every account's
// usage from the Codex endpoint, so Claude accounts 401'd on every sweep and
// scored zero forever, leaving the scheduler blind.
func (s Server) ScoreOAuthAccounts(ctx context.Context, available []accounts.Account) ([]selectacct.Score, int) {
	if s.ScoreAccounts != nil {
		return s.ScoreAccounts(ctx, available)
	}
	return s.scoreAccounts(ctx, available)
}

func (s Server) scoreAccounts(ctx context.Context, available []accounts.Account) ([]selectacct.Score, int) {
	// Seed each account from the scheduler's current score so a refresh that
	// can't get FRESH usage data for an account preserves its last known score
	// instead of overwriting it. Previously a refresh built every score from
	// scratch and, when the usage cache served stale "last good" cooked data
	// (the upstream usage endpoint rate-limits under load), it clobbered
	// healthy accounts to exhausted and the router then routed traffic to dead
	// accounts. A score is only overwritten on confident, fresh evidence.
	current := s.Scheduler
	if s.SchedulerRef != nil {
		current = s.SchedulerRef.RefreshSeed()
	}
	scores := make([]selectacct.Score, 0, len(available))
	scoreByID := make(map[string]int, len(available))
	for _, account := range available {
		scoreProvider := schedulerAccountProvider(account.Provider)
		seed := current.ScoreFor(scoreProvider, account.ID)
		seed.AccountID = account.ID
		seed.Provider = scoreProvider
		seed.Fresh = false // carried forward until a fresh fetch overwrites it
		if account.AuthMode == accounts.AuthModeAPIKey {
			seed.Headroom = 0.01
			seed.ShortHeadroom = 0.01
			// An API key is billed per token, not from subscription model
			// pools, so a missing Opus/Sonnet/Fable bucket says nothing about
			// whether it can serve that model. Without this, ForModel scores
			// every key zero in a model pool and the key would rank as an
			// exhausted key behind exhausted subscriptions.
			seed.MissingModelSupport = selectacct.ModelSupportUnknown
		}
		scoreByID[selectacct.ScoreKey(scoreProvider, account.ID)] = len(scores)
		scores = append(scores, seed)
	}

	client := (*http.Client)(nil)
	if s.AccountRef != nil {
		client = s.AccountRef.client
	}
	if client == nil {
		client = &http.Client{Timeout: defaultUsageFetchTimeout}
	}
	// Keep one wall-clock budget for the entire pool. A per-account deadline
	// after semaphore acquisition would make a sweep grow by five seconds per
	// batch. Accounts that do not acquire a slot preserve their scheduler seed,
	// so a saturated upstream cannot erase prior routing evidence.
	sweepCtx, cancelSweep := context.WithTimeout(ctx, usageStatusFetchTimeout)
	defer cancelSweep()
	// Score accounts in parallel without allowing an unbounded number of
	// refresh/usage pairs to occupy transports and provider endpoints.
	scored := 0
	var scoreMu sync.Mutex
	var wg sync.WaitGroup
	// The revoked and known-dead skips in the loop below are keyed by the
	// credential identity held in memory, which another process can have
	// replaced in the profile's store since (PATCHES §34.5: Claude Code
	// rotating its own item, an in-place re-login). A skipped account is
	// never refreshed, so the store is read first (no provider request), and
	// a different identity there that is neither revoked nor dead is scored
	// in its place; the refresh then reads it again under its lock. The skip
	// used to hold such an account out until a reload or a usage-status
	// sweep.
	storedReplacement := func(account accounts.Account) (accounts.Account, bool) {
		stored, ok := s.AccountRef.storedClaudeCredential(sweepCtx, account)
		if !ok {
			return account, false
		}
		if _, revoked := claudeCredentialRevokedSince(s.claudeCostStore(), stored); revoked {
			return account, false
		}
		if _, dead := s.AccountRef.terminalCredFailure(stored); dead {
			return account, false
		}
		return stored, true
	}
	width := accountFetchConcurrencyFor(len(available))
	window := newOrderedFetchWindow(width)
	for _, index := range rotatedIndexes(len(available), s.AccountRef.nextSweepStart(width)) {
		account := available[index]
		if account.AuthMode != accounts.AuthModeOAuth {
			continue
		}
		reverifyClaudeQuota := false
		livenessOnly := false
		if s.SchedulerRef != nil {
			currentScore := current.ScoreFor(schedulerAccountProvider(account.Provider), account.ID)
			if _, blocked := knownAccountWideQuotaReset(currentScore, time.Now()); blocked {
				if account.Provider == accounts.ProviderClaude && scoreWeeklyCooked(currentScore, time.Now()) &&
					s.AccountRef.claimClaudeQuotaProbe(account, time.Now()) {
					reverifyClaudeQuota = true
				} else if !s.SchedulerRef.UpdatedAt().IsZero() {
					// The provider has already supplied every binding account-wide
					// reset time. Preserve the measured state without a new probe.
					// A re-login invalidates the score timestamp and bypasses this.
					// A Claude credential can still die while it waits for its
					// reset, so it gets a sparse liveness probe that never
					// touches its score.
					if account.Provider != accounts.ProviderClaude ||
						!s.AccountRef.claudeHealth().claimLivenessProbe(account.ID, time.Now()) {
						continue
					}
					livenessOnly = true
				}
			}
		}
		if _, revoked := claudeCredentialRevokedSince(s.claudeCostStore(), account); revoked {
			// Refreshing a dead credential would give it a new fingerprint
			// and silently return it to routing.
			replacement, replaced := storedReplacement(account)
			if !replaced {
				scoreMu.Lock()
				setZeroScore(scores, scoreByID, schedulerAccountProvider(account.Provider), account.ID)
				scoreMu.Unlock()
				continue
			}
			account = replacement
		}
		if failure, dead := s.AccountRef.terminalCredFailure(account); dead {
			replacement, replaced := storedReplacement(account)
			if !replaced {
				if s.Logger != nil {
					s.Logger.Debug("skipping account with known-dead credential", "account", account.ID, "error", failure)
				}
				scoreMu.Lock()
				setZeroScore(scores, scoreByID, schedulerAccountProvider(account.Provider), account.ID)
				scoreMu.Unlock()
				continue
			}
			account = replacement
		}
		turn := window.ticket()
		wg.Add(1)
		go func(account accounts.Account) {
			defer wg.Done()
			defer window.release()
			if !acquireOrderedFetchSlot(sweepCtx, turn) {
				return
			}
			refreshCtx := accounts.WithCodexRefreshReason(sweepCtx, "proxy.score-accounts")
			refreshed, err := s.refreshAccount(refreshCtx, account)
			s.AccountRef.noteCredResult(account, err)
			if err != nil {
				if s.Logger != nil {
					s.Logger.Warn("account reload refresh failed", "account", account.ID, "error", err)
				}
				// Only zero on a confident auth failure (dead/invalid token).
				// Transient refresh errors preserve the seed. A credential read
				// that reached no verdict is transient however its message
				// reads: this zero is carried forward as the next sweep's seed
				// and scores the account evicted, the one state that moves a
				// warm session (agentclaude.ErrCredentialUnchecked). A store that
				// refused, or stayed silent past its bound, is a verdict: its
				// text is auth-shaped on purpose and zeroes like a dead login
				// (agentclaude.ErrCredentialUnavailable). A terminal credential
				// error (isTerminalCredentialError: one of its error types, such
				// as the Codex store's isolation gate and host claim, which refuse
				// in words no auth marker matches, or one of its terminal texts)
				// zeroes too: noteCredResult above has already marked the account
				// dead, so this sweep scores it out instead of the next.
				if (authLikeUsageError(err.Error()) || isTerminalCredentialError(err)) &&
					!errors.Is(err, agentclaude.ErrCredentialUnchecked) {
					scoreMu.Lock()
					setZeroScore(scores, scoreByID, schedulerAccountProvider(account.Provider), account.ID)
					scoreMu.Unlock()
				}
				return
			}
			if _, revoked := claudeCredentialRevokedSince(s.claudeCostStore(), refreshed); revoked {
				// The revoked overlay already keeps this account out of
				// routing; probing usage only draws 429s until re-login.
				scoreMu.Lock()
				setZeroScore(scores, scoreByID, schedulerAccountProvider(account.Provider), account.ID)
				scoreMu.Unlock()
				return
			}
			if livenessOnly {
				s.AccountRef.probeClaudeLiveness(sweepCtx, client, refreshed)
				return
			}
			var windows []accounts.UsageWindow
			var fresh bool
			var measuredAt time.Time
			if reverifyClaudeQuota {
				// The probe's reading is as old as its start (PATCHES §29).
				measuredAt = time.Now()
				windows, err = s.AccountRef.claudeFableProbe(sweepCtx, client, refreshed)
				fresh = err == nil && fableProbeHasPrimaryWindows(windows)
				if err == nil && !fresh {
					return
				}
			} else {
				windows, fresh, measuredAt, err = s.fetchAccountUsageWindows(sweepCtx, client, refreshed)
			}
			if err != nil {
				if s.Logger != nil {
					s.Logger.Warn("account reload usage fetch failed", "account", account.ID, "error", err)
				}
				// Auth failures mean the account is unusable; zero it so the
				// scheduler avoids it. Transient failures preserve the seed.
				if authLikeUsageError(err.Error()) {
					scoreMu.Lock()
					setZeroScore(scores, scoreByID, schedulerAccountProvider(account.Provider), account.ID)
					scoreMu.Unlock()
				}
				return
			}
			if !fresh {
				// Stale last-known-good windows are not a confident signal. Keep
				// the seeded score rather than risk demoting a healthy account.
				return
			}
			// The saved reset this read carried, else the fallback's last
			// answer: what the sweep publishes on the row (PATCHES §56). The
			// sweep starts the fallback reads; this never does.
			reset := s.AccountRef.usageReadReset(refreshed, false)
			scoreMu.Lock()
			defer scoreMu.Unlock()
			scoreProvider := schedulerAccountProvider(account.Provider)
			if idx, ok := scoreByID[selectacct.ScoreKey(scoreProvider, account.ID)]; ok {
				next := scoreFromUsageWindows(scoreProvider, account.ID, windows)
				next.Fresh = true
				next.MeasuredAt = measuredAt
				// scores[idx] is still this account's seed.
				next.ResetHeldUntil = resetHeldUntil(reset, scores[idx], time.Now())
				scores[idx] = next
				scored++
			}
		}(account)
	}
	wg.Wait()
	return scores, scored
}

// usageScoreRefreshTimeout bounds one whole score-refresh sweep (every OAuth
// account's token refresh plus usage fetch, serially). The sweep runs detached
// from the triggering request's context, so this deadline is the only thing
// keeping a wedged upstream from holding the refresh claim -- and, on a
// never-scored scheduler, that request's account selection -- open
// indefinitely.
const usageScoreRefreshTimeout = 60 * time.Second

func setZeroScore(scores []selectacct.Score, scoreByID map[string]int, provider accounts.Provider, accountID string) {
	if idx, ok := scoreByID[selectacct.ScoreKey(provider, accountID)]; ok {
		scores[idx] = selectacct.Score{AccountID: accountID, Provider: provider, Headroom: 0, ShortHeadroom: 0}
	}
}

// refreshUsageScoresIfStale rebuilds the scheduler from every OAuth account's
// usage, across all providers. Scoring the full list (not just the requesting
// provider's accounts) matters because FinishRefreshForAccountGeneration replaces the scheduler
// wholesale: a codex-triggered refresh must not wipe claude scores or vice
// versa.
//
// It runs synchronously. The request path goes through
// refreshUsageScoresForRequest instead, which waits only on a scheduler that
// has never been scored.
func (s Server) refreshUsageScoresIfStale(ctx context.Context) {
	allAccounts, accountGeneration, ok := s.claimUsageScoreRefresh(ctx)
	if !ok {
		return
	}
	s.runClaimedUsageScoreRefresh(ctx, allAccounts, accountGeneration)
}

// refreshUsageScoresForRequest is the request path's refresh (selection, the
// usage failover's pick, retryAccount). Scores that exist but are older than
// UsageScoreTTL are served as they are while ONE background refresh replaces
// them -- the SchedulerRef claim is the single flight -- so no request waits
// on a pool-wide sweep. Only a ref with no scores to route on sweeps inline
// (upstream #378; PATCHES section 44): a zero SchedulerRef, or one told to
// re-score first (SetUpdatedAt(time.Time{}), a redeemed rate-limit reset).
// An account reload also leaves the scores stale but not absent; see
// SchedulerRef.Scored. serve seeds scores at start, so in the daemon only the
// request after a redeemed reset waits.
//
// The background sweep is Lifecycle work: graceful shutdown waits for it,
// and a draining process starts none (Lifecycle.StartBackground).
//
// The sweep used to run inline on whichever request found the scores stale:
// every account's credential read and refresh plus its usage fetch, up to
// usageScoreRefreshTimeout (60 s). With a 30 s TTL that was one request in
// every half minute of traffic, and on the laptop the keychain reads alone can
// take seconds. Exhaustion, credential and capacity marks are request-time
// overlays, not part of the sweep, so a request routed on the previous scores
// still avoids every account the upstream has refused since.
func (s Server) refreshUsageScoresForRequest(ctx context.Context) {
	if s.CredentialBroker != nil || s.SchedulerRef == nil || !s.SchedulerRef.Stale(s.UsageScoreTTL) {
		return
	}
	if !s.SchedulerRef.Scored() {
		s.refreshUsageScoresIfStale(ctx)
		return
	}
	if _, blocked := s.allOAuthAccountsWaitingForReset(time.Now()); blocked {
		// A fresh status probe cannot beat the known provider reset clock.
		// Keep the saved exhaustion state and avoid request-triggered sweeps
		// (upstream #549). After the never-scored check above, so a redeemed
		// reset still re-scores before routing (PATCHES §44.3).
		return
	}
	if s.Lifecycle.Draining() {
		// Routes on the scores it has: a sweep started now could outlive the
		// drain.
		return
	}
	allAccounts, accountGeneration, ok := s.claimUsageScoreRefresh(ctx)
	if !ok {
		return
	}
	detached := context.WithoutCancel(ctx)
	run := func() {
		defer func() {
			// runClaimedUsageScoreRefresh has already released the claim; a
			// panic in a background sweep must not take the process down.
			if recovered := recover(); recovered != nil && s.Logger != nil {
				s.Logger.Error("background usage score refresh panicked", "panic", fmt.Sprint(recovered))
			}
		}()
		s.runClaimedUsageScoreRefresh(detached, allAccounts, accountGeneration)
	}
	if s.startBackgroundScoreRefresh != nil {
		s.startBackgroundScoreRefresh(run)
		return
	}
	if !s.Lifecycle.StartBackground(run) {
		// The drain began after the check above. The claim is taken: run it
		// here, in the handler graceful shutdown already waits for.
		run()
	}
}

// claimUsageScoreRefresh takes the SchedulerRef refresh claim when the scores
// are stale. A true result obliges the caller to run
// runClaimedUsageScoreRefresh, which releases it.
func (s Server) claimUsageScoreRefresh(ctx context.Context) ([]accounts.Account, uint64, bool) {
	// See reloadAccounts: in team mode refreshing local OAuth accounts rotates
	// refresh tokens the vault owns, which invalidates them for both sides.
	if s.CredentialBroker != nil {
		return nil, 0, false
	}
	if s.SchedulerRef == nil {
		return nil, 0, false
	}
	allAccounts, accountGeneration := s.accountListSnapshotContext(ctx)
	if !s.SchedulerRef.BeginRefreshIfStaleForAccountGeneration(s.UsageScoreTTL, accountGeneration) {
		return nil, 0, false
	}
	return allAccounts, accountGeneration, true
}

func (s Server) runClaimedUsageScoreRefresh(ctx context.Context, allAccounts []accounts.Account, accountGeneration uint64) {
	// The Begin claim set refreshing=true, and nothing else can clear it: a
	// panic anywhere below (swallowed by net/http's per-request recover)
	// would leave every future BeginRefresh returning false, freezing usage
	// scores for the life of the process. Release the claim on the way out
	// if no Finish call has.
	finished := false
	defer func() {
		if !finished {
			s.SchedulerRef.FinishRefreshForAccountGeneration(selectacct.Scheduler{}, false, accountGeneration)
		}
	}()
	availableAccounts := oauthAccounts(allAccounts)
	scoreAccounts := s.ScoreAccounts
	if scoreAccounts == nil {
		scoreAccounts = s.scoreAccounts
	}
	// The refresh is claimed by whichever request happened to find the scores
	// stale. Its context must not be that request's: a client that disconnects
	// or times out mid-refresh cancels every remaining per-account refresh and
	// usage fetch with "context canceled", and FinishRefresh still stamps the
	// TTL window, so one impatient client starves the whole pool of fresh
	// scores for another full TTL — repeatedly, under load, which pinned
	// exhausted accounts as exhausted long after their windows reset. Detach
	// from the caller's cancellation and bound the refresh on its own clock.
	scoreCtx, cancelScore := context.WithTimeout(context.WithoutCancel(ctx), usageScoreRefreshTimeout)
	defer cancelScore()
	scores, scored := scoreAccounts(scoreCtx, availableAccounts)
	if scored == 0 {
		s.SchedulerRef.FinishRefreshForAccountGeneration(selectacct.Scheduler{}, false, accountGeneration)
		finished = true
		// A pool with no OAuth accounts has nothing to score; the background
		// refresher would otherwise warn about it every TTL.
		if s.Logger != nil && len(availableAccounts) > 0 {
			s.Logger.Warn("usage score refresh skipped", "reason", "no fresh OAuth usage scores")
		}
		return
	}
	scheduler := selectacct.NewScheduler(scores)
	if s.Sessions != nil {
		scheduler = scheduler.WithSessionCounts(SchedulerSessionCounts(s.Sessions))
	}
	finished = true
	if !s.SchedulerRef.FinishRefreshForAccountGeneration(scheduler, true, accountGeneration) {
		if s.Logger != nil {
			s.Logger.Debug("usage score refresh discarded after account reload")
		}
		return
	}
	if s.AccountRef != nil {
		// The score sweep already fetched these windows. Publish the same
		// observations to the controller snapshot so `sr status` can render
		// reset countdowns without another provider poll.
		s.AccountRef.RefreshUsageStatusSnapshotFromWindows(scores...)
	}
	if s.Logger != nil {
		s.Logger.Debug("usage scores refreshed", "accounts", len(availableAccounts), "scored", scored)
	}
}
