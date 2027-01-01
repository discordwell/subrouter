package proxy

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/providers"
	"github.com/discordwell/subrouter/selectacct"
)

type usageStatusSnapshot struct {
	status AccountUsageStatus
	at     time.Time
}

const (
	// usagePagePatience is how long a sweep that somebody looks at waits for one page. A slower
	// one is read to its end (accounts.UsagePageTimeout), and the next sweep has it.
	usagePagePatience = 15 * time.Second
	// ScoreSweepTimeout is how long a round that scores the accounts waits for their pages in
	// all when a chat, a command or a new worker waits for it. A slower page is read to its end,
	// and the next round has it. A round that nobody waits for has usageScoreRefreshTimeout, or
	// it would only ever reach the first accounts of a pool whose pages are slow.
	ScoreSweepTimeout = 5 * time.Second
	// accountFetchConcurrency is the floor for parallel usage fetches in one
	// sweep; accountFetchConcurrencyFor raises it for larger pools.
	accountFetchConcurrency = 4
	// accountFetchBatchesPerSweep bounds how many sequential batches a sweep
	// needs to cover the whole pool, so a growing pool widens the semaphore
	// instead of starving whichever accounts happen to be queued last.
	accountFetchBatchesPerSweep = 4
	maxAccountFetchConcurrency  = 32
)

const usageStatusCacheTTL = 30 * time.Second
const usageStatusLastGoodTTL = 15 * time.Minute

// usageSweepTimeout bounds a live sweep on ITS OWN clock, never the caller's.
//
// The sweep's result is shared state: it is cached for usageStatusCacheTTL and
// served to every reader, and the scheduler is refreshed from it. Running it
// under the request context tied that shared state to whichever caller
// happened to arrive first after the cache expired. A peer daemon probing this
// endpoint with a 3 s cap, or `sr status` with its 5 s cap, hung up mid-sweep;
// the Codex phase had used the budget, so every Claude profile then failed
// instantly with "context canceled" -- and THAT was cached for 30 s, published
// as auth_valid:false, and read by the peer as a pool with no usable Claude
// account. Ten healthy accounts reported dead, from a caller that merely left.
//
// A var so a test can shrink it; the value is sized for two provider phases
// of refresh (15 s client default) plus usage fetch (10 s) with slack.
var usageSweepTimeout = 60 * time.Second

// sweepCut reports whether err is the sweep's own clock running out rather
// than a verdict about the account. A cut row is published as UNCHECKED:
// auth_checked:false with the error attached, never auth_valid:false, because
// "we did not get to look" and "we looked and it is dead" are opposite facts
// to a reader deciding whether to route to this account.
//
// Judged on the error's shape ALONE, never on whether the clock has since run
// out: the token exchange runs on its own clock (accounts.Exchange),
// so a refresh that started inside the sweep can return a real verdict --
// invalid_grant -- after the sweep's deadline, and that verdict must stand.
//
// A local credential read that reached no verdict is the same fact from the
// other end: the keychain or credentials file did not answer, so nobody
// looked (agentclaude.ErrCredentialUnchecked). It used to reach this row as
// `has no access token`, published auth_valid:false, which the peer reads as
// a dead account.
func sweepCut(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, agentclaude.ErrCredentialUnchecked) ||
		isContextErrorMessage(err.Error())
}

// UsageStatuses serves a cached sweep when one is fresh, and backfills
// accounts whose live usage fetch transiently failed (the upstream usage
// endpoints rate-limit bursts) with their last-known-good windows, so brief
// 429s do not blank a healthy account's quota display.
//
// One sweep at a time, and only the caller that starts it waits for it. A
// caller arriving while a sweep is running is handed the previous snapshot
// (stale-while-revalidate): the alternative -- queueing behind a sweep that
// now runs to completion on its own clock -- made every request that hit the
// peer probe during a sweep burn its 3 s cap and read the peer as unmeasured.
// A caller with no snapshot at all waits for the running sweep rather than
// starting a second one.
//
// The sweep runs on a context detached from its caller's cancel (bounded by
// usageSweepTimeout), so a client disconnecting neither aborts the sweep
// other callers wait on nor holds the lock that cache invalidation needs.
func (r *AccountRef) UsageStatuses(ctx context.Context) []AccountUsageStatus {
	out, _ := r.UsageStatusesAvailable(ctx)
	return out
}

// UsageStatusesAvailable is UsageStatuses with "no answer" made distinct from
// "no accounts". The bool is false only when this caller had no snapshot to
// serve and its context ended before the running sweep landed. A handler must
// turn that into an error status, never into an empty list: a peer reads an
// empty list as a measured-empty pool and stops routing here.
func (r *AccountRef) UsageStatusesAvailable(ctx context.Context) ([]AccountUsageStatus, bool) {
	if r == nil {
		return nil, true
	}
	for {
		r.usageStatusMu.Lock()
		if r.usageStatusCache != nil && !r.usageStatusAt.IsZero() && time.Since(r.usageStatusAt) < usageStatusCacheTTL {
			out := append([]AccountUsageStatus(nil), r.usageStatusCache...)
			r.usageStatusMu.Unlock()
			return out, true
		}
		if inflight := r.usageStatusSweep; inflight != nil {
			if r.usageStatusCache != nil {
				out := append([]AccountUsageStatus(nil), r.usageStatusCache...)
				r.usageStatusMu.Unlock()
				return out, true
			}
			r.usageStatusMu.Unlock()
			select {
			case <-inflight.done:
				continue
			case <-ctx.Done():
				return nil, false
			}
		}
		sweep := &usageStatusSweep{done: make(chan struct{}), epoch: r.usageStatusEpoch}
		r.usageStatusSweep = sweep
		r.usageStatusMu.Unlock()
		return r.runUsageStatusSweep(ctx, sweep), true
	}
}

// UsageStatusesFreshAvailable starts a live status sweep for an explicit user request.
// A sweep already in progress is shared instead of being invalidated and
// restarted, so concurrent `sr status` callers cannot stampede the provider.
//
// It makes "no answer" distinct from "no accounts", as UsageStatusesAvailable
// does: false when the shared sweep this caller joined did not land before its
// context ended, or ended without publishing (it panicked).
func (r *AccountRef) UsageStatusesFreshAvailable(ctx context.Context) ([]AccountUsageStatus, bool) {
	if r == nil {
		return nil, true
	}
	r.usageStatusMu.Lock()
	if sweep := r.usageStatusSweep; sweep != nil {
		r.usageStatusMu.Unlock()
		select {
		case <-sweep.done:
			return append([]AccountUsageStatus(nil), sweep.result...), sweep.completed
		case <-ctx.Done():
			return nil, false
		}
	}
	r.usageStatusAt = time.Time{}
	r.usageStatusCache = nil
	r.usageStatusEpoch++
	// The status lock is held while clearing the per-account observation so
	// the sweep cannot start between invalidation and the live request.
	r.usageWindowsMu.Lock()
	for key := range r.usageWindows {
		// Force the next read to contact the provider, but retain the last
		// windows so a transient 429 can still render reset metadata.
		r.outdateUsageLocked(key, time.Now())
	}
	r.usageWindowsLatest = nil
	// Keep provider Retry-After failures across an explicit refresh. The
	// refresh makes successful observations stale, but it must not turn a
	// known cooldown into a new upstream request on every `sr status`.
	r.usageWindowsEpoch++
	r.usageWindowsMu.Unlock()
	sweep := &usageStatusSweep{done: make(chan struct{}), epoch: r.usageStatusEpoch}
	r.usageStatusSweep = sweep
	r.usageStatusMu.Unlock()
	return r.runUsageStatusSweep(ctx, sweep), true
}

// outdateUsageLocked has the next read of key go to its provider. The reading stays for the
// case that this fails, and gets no younger. The caller holds usageWindowsMu.
func (r *AccountRef) outdateUsageLocked(key string, now time.Time) {
	entry := r.usageWindows[key]
	if stale := now.Add(-usageWindowsTTL - time.Second); entry.at.After(stale) {
		entry.at = stale
		r.usageWindows[key] = entry
	}
}

// UsageStatusSnapshot returns the most recent usage sweep without starting a
// provider request. Status is an observation of the controller's last known
// state, while routing refreshes remain responsible for deciding when to fetch
// live quota. The bool is false until the controller has completed a sweep.
func (r *AccountRef) UsageStatusSnapshot() ([]AccountUsageStatus, bool) {
	if r == nil {
		return nil, false
	}
	r.usageStatusMu.Lock()
	defer r.usageStatusMu.Unlock()
	if r.usageStatusCache == nil {
		return nil, false
	}
	return append([]AccountUsageStatus(nil), r.usageStatusCache...), true
}

// RefreshUsageStatusSnapshotFromWindows republishes the last usage snapshot
// from the per-account window cache. Score refreshes already populate that
// cache, so this keeps status current without starting a second provider sweep.
//
// It updates the windows of rows the last sweep published, and nothing else
// (upstream #544 also created rows and restamped the cache clock):
//   - No sweep snapshot (none yet, or InvalidateUsageStatusCache dropped it):
//     nothing is published. A row built here from one fresh score was a
//     snapshot missing every other account, served as fresh; a peer reads an
//     account missing from a measured body as gone and ends its hold
//     (cachedHoldVerdict). An invalidation is answered by a real sweep.
//   - usageStatusAt keeps the age of the last sweep. Restamping it on every
//     Claude reply and score refresh kept the 30 s cache young forever under
//     traffic, so the sweep -- the only thing that re-checks credentials and
//     publishes auth_valid, sweep_cut and error rows, and starts the §46
//     fallback read -- never ran again.
//
// It persists the snapshot (persistUsageStatusSnapshot: two fsyncs), also where it
// had no row to publish: the next worker goes on from what this one asked. The
// passive reply path uses refreshUsageStatusRowsFromWindows without it, so a
// reply's headers never wait on the disk.
func (r *AccountRef) RefreshUsageStatusSnapshotFromWindows(scores ...selectacct.Score) {
	r.refreshUsageStatusRowsFromWindows(true, scores...)
}

// refreshUsageStatusRowsFromWindows is RefreshUsageStatusSnapshotFromWindows
// with the persist step optional.
func (r *AccountRef) refreshUsageStatusRowsFromWindows(persist bool, scores ...selectacct.Score) {
	if r == nil {
		return
	}
	var rows []AccountUsageStatus
	if persist {
		defer func() { r.persistUsageStatusSnapshot(rows) }()
	}
	r.usageStatusMu.Lock()
	publishEpoch := r.usageStatusEpoch
	r.usageStatusMu.Unlock()
	accountsSnapshot, _ := r.Snapshot()
	r.usageWindowsMu.Lock()
	windows := make(map[string]usageWindowsEntry, len(r.usageWindows))
	for key, entry := range r.usageWindows {
		entry.windows = append([]accounts.UsageWindow(nil), entry.windows...)
		windows[key] = entry
	}
	r.usageWindowsMu.Unlock()
	if len(windows) == 0 {
		return
	}
	freshByKey := make(map[string]struct{}, len(scores))
	for _, score := range scores {
		if score.Fresh {
			freshByKey[selectacct.ScoreKey(score.Provider, score.AccountID)] = struct{}{}
		}
	}
	filterFresh := len(scores) > 0

	r.usageStatusMu.Lock()
	if publishEpoch != r.usageStatusEpoch || r.usageStatusCache == nil {
		r.usageStatusMu.Unlock()
		return
	}
	rows = append(rows, r.usageStatusCache...)
	rowByKey := make(map[string]int, len(rows))
	for i, row := range rows {
		rowByKey[row.ID+"\x00"+string(accountProviderFor(row.Provider))] = i
	}
	for _, account := range accountsSnapshot {
		provider := accountProviderFor(accountProviderOrCodex(account))
		key := account.ID + "\x00" + string(accountProviderOrCodex(account))
		entry, ok := windows[key]
		if !ok && provider != accountProviderOrCodex(account) {
			key = account.ID + "\x00" + string(provider)
			entry, ok = windows[key]
		}
		if !ok {
			continue
		}
		if filterFresh {
			if _, fresh := freshByKey[selectacct.ScoreKey(provider, account.ID)]; !fresh {
				continue
			}
		}
		statusKey := account.ID + "\x00" + string(provider)
		idx, exists := rowByKey[statusKey]
		if !exists {
			// Not in the last sweep (added since, or cut from it): the next
			// sweep publishes it with its credential verdict; a row made up
			// here would claim auth_checked without a check.
			continue
		}
		row := rows[idx]
		if !row.UsageFetchedAt.IsZero() && !entry.at.After(row.UsageFetchedAt) {
			continue
		}
		row.Provider = provider
		// A score refresh can observe only Claude's model-specific buckets
		// (the supplemental probe deliberately caches those separately). Keep
		// account-wide 5h/7d and other previously observed buckets when a newer
		// partial observation arrives, while letting matching keys from the new
		// observation replace the old values. This prevents a feature-only
		// refresh from erasing the reset windows sr status needs to display.
		mergedWindows := append([]accounts.UsageWindow(nil), entry.windows...)
		if len(row.Windows) > 0 && len(entry.windows) > 0 {
			mergedWindows = mergeUsageWindows(row.Windows, entry.windows)
		}
		row.Windows = mergedWindows
		row.UsageFresh = true
		// The reading these windows came from is when the row was measured
		// (PATCHES §29), as a sweep's row says: its start, not when passive
		// reply headers arrived (usageWindowsEntry.measuredAt).
		row.UsageMeasuredAt = entry.measuredAt()
		// One timestamp describes the account-wide reset cells rendered by
		// sr status. A feature-only refresh must not re-anchor older relative
		// reset durations as if the account-wide endpoint had just answered.
		accountWideObserved := false
		for _, window := range entry.windows {
			if window.Feature == "" && window.ExtraUsage == nil {
				accountWideObserved = true
				break
			}
		}
		if accountWideObserved || row.UsageFetchedAt.IsZero() {
			row.UsageFetchedAt = entry.at
		}
		row.QuotaUsageKnown = len(mergedWindows) > 0
		row.ExtraUsage = extraUsageFromWindows(mergedWindows)
		row.Error = ""
		rows[idx] = row
		if r.lastGoodUsage != nil {
			// What a sweep shows while the usage page refuses is this, and not
			// the page's last answer, so that other machines know as much.
			r.lastGoodUsage[statusKey] = usageStatusSnapshot{status: row, at: row.UsageFetchedAt}
		}
	}
	r.usageStatusCache = rows
	r.usageStatusMu.Unlock()
}

// usageStatusSweep is one live status sweep shared by concurrent callers.
type usageStatusSweep struct {
	done   chan struct{}
	epoch  uint64
	result []AccountUsageStatus
	// completed is set when the sweep ran to its end and result is its
	// answer; false after a panic, when result is nil and means nothing.
	completed bool
}

// runUsageStatusSweep runs one live sweep and publishes it, in the goroutine
// of the caller that started it. Detached from the caller's cancellation and
// bounded by usageSweepTimeout: a caller that hangs up gets no answer, and the
// sweep it started still finishes, so the cache and the scheduler are filled
// from a complete pass instead of from however far that caller's patience
// reached. Values (refresh reason, breadcrumbs) ride along; only the cancel is
// dropped.
//
// Not a bare goroutine (upstream #378 runs it in one): the sweep refreshes
// OAuth tokens, and graceful shutdown waits for the handler running it, never
// for a stray goroutine. A process that exits between the provider's rotation
// and the save keeps a spent refresh token (PATCHES §18, §44.3).
func (r *AccountRef) runUsageStatusSweep(ctx context.Context, sweep *usageStatusSweep) []AccountUsageStatus {
	sweepCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageSweepTimeout)
	defer cancel()
	// Waiters wake only after the slot is released (deferred below, so it
	// runs first), so one that finds no snapshot starts the next sweep
	// instead of finding this finished one still in place. On a panic this
	// is what keeps every later no-snapshot reader from parking forever:
	// net/http recovers the panic; this state would not.
	defer close(sweep.done)
	defer func() {
		r.usageStatusMu.Lock()
		if r.usageStatusSweep == sweep {
			r.usageStatusSweep = nil
		}
		r.usageStatusMu.Unlock()
	}()
	out := r.usageStatusesLive(sweepCtx)
	r.usageStatusMu.Lock()
	sweep.result = r.mergeUsageStatusesLocked(out, sweep.epoch)
	sweep.completed = true
	persist := sweep.epoch == r.usageStatusEpoch && len(sweep.result) > 0
	result := append([]AccountUsageStatus(nil), sweep.result...)
	r.usageStatusMu.Unlock()
	if persist {
		r.persistUsageStatusSnapshot(result)
	}
	return result
}

// mergeUsageStatusesLocked backfills transient failures from last-known-good
// snapshots and caches the sweep unless the cache was invalidated while it
// ran. Callers hold usageStatusMu.
func (r *AccountRef) mergeUsageStatusesLocked(out []AccountUsageStatus, epoch uint64) []AccountUsageStatus {
	// A superseded sweep may finish after a newer refresh. Let its callers
	// receive their results without publishing old quota history: these rows
	// may describe accounts that were added, removed or re-authed since.
	if epoch != r.usageStatusEpoch {
		return out
	}
	now := time.Now()
	if r.lastGoodUsage == nil {
		r.lastGoodUsage = map[string]usageStatusSnapshot{}
	}
	for i := range out {
		status := out[i]
		key := status.ID + "\x00" + string(status.Provider)
		if status.AccountWideUsageFresh {
			// The ordinary account-wide usage endpoint answered, but a
			// model-specific supplementary bucket was older than the routing
			// freshness cadence. Keep the new 5h/weekly values visible and
			// retain them as the fallback, without treating stale model data as
			// a fresh scheduler score.
			snapshot := status
			snapshot.UsageFresh = true
			r.lastGoodUsage[key] = usageStatusSnapshot{status: snapshot, at: status.UsageFetchedAt}
			status.UsageFresh = false
			out[i] = status
			continue
		}
		if status.UsageFresh {
			// A successful response may intentionally contain no windows. Record
			// that empty result instead of resurrecting older limits. Keep the
			// provider observation time in the wire status so clients can show
			// how old the numbers are.
			if status.UsageFetchedAt.IsZero() {
				status.UsageFetchedAt = now.UTC()
				out[i] = status
			}
			// UsageFresh also covers a hit in the short in-process window cache.
			// Age the last-good fallback from the provider observation rather than
			// this sweep, otherwise repeated cache hits can keep old quota alive
			// indefinitely past usageStatusLastGoodTTL.
			snapshotAt := status.UsageFetchedAt
			if snapshotAt.IsZero() {
				snapshotAt = now
			}
			r.lastGoodUsage[key] = usageStatusSnapshot{status: status, at: snapshotAt}
			continue
		}
		// A refused credential is a verdict, not a blip, even when its text
		// reads like neither.
		if authLikeUsageError(status.Error) || status.CredentialRefused {
			out[i].LoginWorkedAt = r.lastGoodUsage[key].at
			continue
		}
		snapshot, ok := r.lastGoodUsage[key]
		if len(status.Windows) > 0 && status.UsageFetchedAt.After(snapshot.at) {
			continue // the scoring has read it since the last sweep
		}
		if !ok || now.Sub(snapshot.at) > usageStatusLastGoodTTL {
			// A cut row is not a usage endpoint's 429: a refresh the token
			// endpoint answered 429 is published as a cut (sweep_cut,
			// auth_checked:false) and keeps its error, so a peer reads it as
			// unmeasured, never as a throttled live account (PATCHES §28,
			// §29.3b).
			if !status.SweepCut && usageStatusThrottleError(status.Error) {
				// A plain usage-endpoint 429 is a transient observation failure,
				// not quota exhaustion or an authentication failure.
				status.Error = ""
				status.UsageThrottled = true
				status.QuotaStatus = ""
				out[i] = status
			}
			continue
		}
		restored := snapshot.status
		restored.Active = status.Active
		restored.Refreshed = status.Refreshed
		restored.Error = ""
		restored.UsageFresh = false
		restored.UsageThrottled = status.UsageThrottled
		// The last-good windows stand in for display, but this pass reached
		// whatever verdict it reached: a cut row stays cut (and, if the cut
		// landed before the credential was looked at, stays unchecked).
		restored.SweepCut = status.SweepCut
		restored.AuthChecked = status.AuthChecked
		// The saved reset is this pass's too: it is what the daemon knows now
		// (usageReadReset). Upstream restores the whole snapshot, reset included.
		restored.ComplimentaryReset = status.ComplimentaryReset
		out[i] = restored
	}
	r.usageStatusCache = append([]AccountUsageStatus(nil), out...)
	r.usageStatusAt = now
	return out
}

// InvalidateUsageStatusCache drops the cached sweep. A sweep already in flight
// still answers its waiters but is not cached; a caller with no snapshot waits
// for it and then starts a new sweep (one sweep at a time, as
// UsageStatusesAvailable says), since it may predate the change that caused
// the invalidation.
func (r *AccountRef) InvalidateUsageStatusCache() {
	if r == nil {
		return
	}
	r.usageStatusMu.Lock()
	defer r.usageStatusMu.Unlock()
	r.usageStatusAt = time.Time{}
	// Dropped, not merely aged: a stale snapshot must not be served in place
	// of the re-sweep that the invalidation exists to force.
	r.usageStatusCache = nil
	r.usageStatusEpoch++
}

func usageStatusThrottleError(message string) bool {
	return saysThrottled.MatchString(message)
}

// accountFetchConcurrencyFor sizes a sweep's semaphore so a pool of n
// fetchable accounts fits inside ScoreSweepTimeout in about
// accountFetchBatchesPerSweep batches. Small pools keep the historical floor;
// the cap bounds concurrent upstream connections from one host.
func accountFetchConcurrencyFor(n int) int {
	width := (n + accountFetchBatchesPerSweep - 1) / accountFetchBatchesPerSweep
	if width < accountFetchConcurrency {
		return accountFetchConcurrency
	}
	if width > maxAccountFetchConcurrency {
		return maxAccountFetchConcurrency
	}
	return width
}

// rotatedIndexes returns 0..n-1 starting at start mod n. Sweeps spawn their
// fetch goroutines in this order, so a sweep that runs out of budget does not
// starve the same tail of the pool every time; the next sweep starts further
// along and the last-good overlay carries the rest.
func rotatedIndexes(n int, start uint64) []int {
	out := make([]int, 0, n)
	if n <= 0 {
		return out
	}
	offset := int(start % uint64(n))
	for k := 0; k < n; k++ {
		out = append(out, (k+offset)%n)
	}
	return out
}

// nextSweepStart reserves the next sweep's starting offset and advances the
// shared rotation by width, the number of accounts one batch admits, so
// consecutive sweeps that run out of budget cover disjoint stretches of the
// pool instead of overlapping on all but one account.
func (r *AccountRef) nextSweepStart(width int) uint64 {
	if r == nil {
		return 0
	}
	if width < 1 {
		width = 1
	}
	return r.sweepRotation.Add(uint64(width)) - uint64(width)
}

// orderedFetchWindow admits sweep goroutines strictly in ticket order with at
// most width running at once. A plain buffered-channel semaphore admits
// whichever blocked goroutine the scheduler wakes, so a budget-starved sweep
// served an arbitrary subset and the rotation could not guarantee that the
// next sweep continues where this one stopped. Every ticket holder must call
// release exactly once, whether or not it ran.
type orderedFetchWindow struct {
	mu       sync.Mutex
	admitted int
	tickets  []chan struct{}
}

func newOrderedFetchWindow(width int) *orderedFetchWindow {
	if width < 1 {
		width = 1
	}
	return &orderedFetchWindow{admitted: width}
}

// ticket reserves the next position in admission order. The returned channel
// is closed when that position may run.
func (w *orderedFetchWindow) ticket() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	turn := make(chan struct{})
	if len(w.tickets) < w.admitted {
		close(turn)
	}
	w.tickets = append(w.tickets, turn)
	return turn
}

// release admits the next ticket in order.
func (w *orderedFetchWindow) release() {
	w.mu.Lock()
	defer w.mu.Unlock()
	next := w.admitted
	w.admitted++
	if next < len(w.tickets) {
		close(w.tickets[next])
	}
}

// acquireOrderedFetchSlot waits for the ticket's turn or the sweep deadline,
// whichever comes first.
func acquireOrderedFetchSlot(ctx context.Context, turn <-chan struct{}) bool {
	select {
	case <-turn:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

// showRead puts what a read of the account's usage through the shared cache gave on row, and
// reports whether it gave meters: none is what the read met in place of them.
func (row *AccountUsageStatus) showRead(read usageWindowsRead) bool {
	if read.err != nil {
		row.SweepCut = sweepCut(read.err)
		row.Error = read.err.Error()
		return false
	}
	// Last-good windows served over a cut fetch: still a cut.
	row.SweepCut = sweepCut(read.servedOver)
	row.Windows = read.windows
	row.ExtraUsage = extraUsageFromWindows(read.windows)
	row.UsageFresh, row.UsageThrottled = read.fresh, read.throttled
	// A reading is as old as its request (PATCHES §29).
	row.UsageMeasuredAt, row.UsageFetchedAt = read.measuredAt, read.measuredAt.UTC()
	row.AccountWideUsageFresh = !read.throttled && !read.fresh && !read.measuredAt.IsZero() && time.Since(read.measuredAt) < usageWindowsTTL
	if row.UsageFetchedAt.IsZero() && read.fresh {
		row.UsageFetchedAt = time.Now().UTC()
	}
	return true
}

func (r *AccountRef) usageStatusesLive(ctx context.Context) []AccountUsageStatus {
	r.askedByOthers()
	storedAccounts, _ := r.store.ListStored()
	active, _ := r.store.DetectActiveAccount()
	claudeProfiles := r.claudeStore.ListProfiles()
	claudeOffset := len(storedAccounts)
	out := make([]AccountUsageStatus, claudeOffset+len(claudeProfiles))
	// The deadline intentionally covers the whole pool rather than each queued
	// account. Status latency must stay bounded as pools grow; entries that do
	// not acquire a slot retain the identity/status seeded below and are retried
	// by the next sweep instead of extending this request by another batch.
	// The status sweep covers all accounts. The short score-fetch deadline
	// previously expired before many profiles even reached the provider.
	// An interactive status check gets the full status-sweep budget.
	// (Upstream #554's usageStatusSweepTimeout; the fork's sweep budget is
	// usageSweepTimeout, which the caller's detached sweep context already
	// carries.)
	sweepCtx, cancelSweep := context.WithTimeout(ctx, usageSweepTimeout)
	defer cancelSweep()
	readPage := func(account accounts.Account) usageWindowsRead {
		pageCtx, cancel := context.WithTimeout(sweepCtx, usagePagePatience)
		defer cancel()
		return r.readUsageWindowsCached(pageCtx, r.client, account)
	}
	var wg sync.WaitGroup
	width := accountFetchConcurrencyFor(len(storedAccounts) + len(claudeProfiles))
	window := newOrderedFetchWindow(width)
	serving := accounts.ReadCodexServingCheck()
	names := accounts.CodexRecordNames(storedAccounts, accounts.StoredCodexAccount.DisplayName)
	for _, i := range rotatedIndexes(len(storedAccounts), r.nextSweepStart(width)) {
		i, stored := i, storedAccounts[i]
		provider := stored.ProviderOrDefault()
		status := AccountUsageStatus{
			AccountStatus: AccountStatus{
				ID:       stored.Email,
				Provider: provider,
				Label:    names[stored.Email],
				Email:    stored.Email,
				Source:   stored.SourcePath(r.store),
			},
			Active: stored.Email == active,
		}
		if provider == accounts.ProviderCodex {
			status.NotServingReason = serving.Refusal(stored)
			serves := status.NotServingReason == ""
			status.Serving = &serves
		}
		if stored.IsAPIKey() {
			status.AuthMode = accounts.AuthModeAPIKey
			status.KeyFingerprint = accounts.APIKeyFingerprint(stored.Auth.OpenAIAPIKey)
			status.PlanType = "api key"
			owner, _, keyedProvider := providers.Find(provider)
			if keyedProvider {
				status.PlanType = cmp.Or(owner.Pays, string(owner.Name)+" api key")
				status.Provider = owner.Name
				status.ProviderEndpoints = ProviderEndpoints(owner.Name)
			}
			out[i] = status
			if keyedProvider {
				turn := window.ticket()
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer window.release()
					if !acquireOrderedFetchSlot(sweepCtx, turn) {
						next := out[i]
						next.SweepCut = true
						next.Error = sweepCtx.Err().Error()
						out[i] = next
						return
					}
					out[i] = r.keyedAPIUsageStatus(sweepCtx, stored, out[i])
				}()
			}
			continue
		}
		status.AuthMode = accounts.AuthModeOAuth
		status.AuthChecked = true
		credential := storedCodexLogin(stored)
		if _, refusal, resting := r.restingLogin(ctx, credential); resting {
			status.showRefusal(refusal)
			out[i] = status
			continue
		}
		out[i] = status
		turn := window.ticket()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer window.release()
			if !acquireOrderedFetchSlot(sweepCtx, turn) {
				// The sweep's own budget ran out before this row got a slot:
				// nobody looked at the credential, so it is published as a cut
				// (sweep_cut, auth_checked:false), never as a verdict.
				next := out[i]
				next.AuthChecked = false
				next.SweepCut = true
				next.Error = sweepCtx.Err().Error()
				out[i] = next
				return
			}
			refreshCtx := accounts.WithCodexRefreshReason(sweepCtx, "usage-status.if-expired")
			refreshed, didRefresh, refreshErr := r.store.RefreshStoredIfExpired(refreshCtx, r.client, stored)
			r.noteCredResult(credential, refreshErr)
			next := out[i]
			next.Refreshed = didRefresh
			if refreshErr != nil {
				next.notRenewed(refreshErr)
				out[i] = next
				return
			}
			next.AuthValid = true
			account, ok := refreshed.Account(refreshed.SourcePath(r.store))
			if !ok {
				next.Error = "account has no access token"
				out[i] = next
				return
			}
			r.replace(account)
			if next.showRead(readPage(account)) {
				r.showUsageBeside(&next, account)
			}
			// The read renews a login that OpenAI calls expired.
			next.Refreshed = next.Refreshed || r.credentialSnapshot(provider, account.ID).Token != account.Token
			out[i] = next
		}()
	}
	activeClaude := r.claudeStore.ActiveProfile()
	for i, profile := range claudeProfiles {
		i, profile := claudeOffset+i, profile
		// The path alone, as claudeProfileEmail takes it: ClaudeConfigDir
		// prepares the shared history under locks with no deadline -- one of
		// them shared by every profile -- which this serial loop cannot afford
		// while the sweep's budget runs (PATCHES §34).
		source := r.claudeStore.PreferredInstancePath(r.claudeStore.InstancePath(profile.Name))
		status := AccountUsageStatus{
			AccountStatus: AccountStatus{
				ID:          profile.Name,
				Provider:    accounts.ProviderClaude,
				AuthMode:    accounts.AuthModeOAuth,
				Email:       claudeProfileEmail(r.claudeStore, profile.Name),
				Source:      source,
				AuthChecked: true,
			},
			Active:   profile.Name == activeClaude,
			PlanType: "unknown",
			Owner:    profile.Owner,
		}
		credential, current := r.claudeLogin(ctx, profile)
		status.LoginEndsAt = current.LoginEndsAt()
		if _, refusal, resting := r.restingLogin(ctx, credential); resting {
			status.showRefusal(refusal)
			out[i] = status
			continue
		}
		out[i] = status
		turn := window.ticket()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer window.release()
			if !acquireOrderedFetchSlot(sweepCtx, turn) {
				// The sweep's own budget ran out before this row got a slot:
				// nobody looked at the credential, so it is published as a cut
				// (sweep_cut, auth_checked:false), never as a verdict.
				next := out[i]
				next.AuthChecked = false
				next.SweepCut = true
				next.Error = sweepCtx.Err().Error()
				out[i] = next
				return
			}
			account, details, didRefresh, err := r.claudeStore.RefreshCredentialDetailsIfExpired(sweepCtx, r.client, profile)
			r.noteCredResult(credential, err)
			next := out[i]
			next.Refreshed = didRefresh
			if err != nil {
				next.notRenewed(err)
				out[i] = next
				return
			}
			next.AuthValid = true
			next.PlanType = details.PlanType()
			next.LoginEndsAt = details.LoginEndsAt()
			// A token that cannot read the saved reset (a setup token) says so,
			// whatever its usage read does, rather than reading as "none"
			// (PATCHES §46).
			if agentclaude.CredentialCannotReadResets(details) {
				next.ComplimentaryReset = agentclaude.UnreadableResetInfo()
			}
			r.replace(account)
			read := readPage(account)
			// The saved resets stand until an answer says otherwise, whatever became
			// of this read (PATCHES §171.1).
			if next.ComplimentaryReset == nil {
				next.ComplimentaryReset = r.usageReadReset(account, read.err == nil && read.fresh)
			}
			next.showRead(read)
			out[i] = next
		}()
	}
	sourceBatches := make([][]AccountUsageStatus, len(r.oauthSources))
	for sourceIndex, source := range r.oauthSources {
		sourceIndex, source := sourceIndex, source
		turn := window.ticket()
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !acquireOrderedFetchSlot(sweepCtx, turn) {
				window.release()
				sourceBatches[sourceIndex] = []AccountUsageStatus{{
					AccountStatus: AccountStatus{
						ID:       string(source.Provider()),
						Provider: source.Provider(),
						AuthMode: accounts.AuthModeOAuth,
						Error:    sweepCtx.Err().Error(),
					},
					SweepCut: true,
				}}
				return
			}
			sourceAccounts, listErr := source.ListAccounts(sweepCtx)
			// The listing slot is released before the per-account fetches so
			// they queue behind the pool like every other account.
			window.release()
			errorRows := 0
			if listErr != nil {
				errorRows = 1
			}
			batch := make([]AccountUsageStatus, errorRows+len(sourceAccounts))
			if listErr != nil {
				batch[0] = AccountUsageStatus{AccountStatus: AccountStatus{
					ID:          string(source.Provider()),
					Provider:    source.Provider(),
					AuthMode:    accounts.AuthModeOAuth,
					AuthChecked: true,
					Error:       listErr.Error(),
				}}
			}
			_, hasUsage := source.(OAuthUsageSource)
			var accountWG sync.WaitGroup
			for accountIndex, sourceAccount := range sourceAccounts {
				accountIndex, sourceAccount := errorRows+accountIndex, sourceAccount
				batch[accountIndex] = AccountUsageStatus{
					AccountStatus: AccountStatus{
						ID:          sourceAccount.ID,
						Provider:    sourceAccount.Provider,
						AuthMode:    accounts.AuthModeOAuth,
						Email:       sourceAccount.Email,
						Source:      sourceAccount.Source,
						AuthChecked: true,
					},
					AccountIdentity: sourceAccount.Label,
				}
				turn := window.ticket()
				accountWG.Add(1)
				go func() {
					defer accountWG.Done()
					defer window.release()
					status := batch[accountIndex]
					if !acquireOrderedFetchSlot(sweepCtx, turn) {
						status.AuthChecked = false
						status.SweepCut = true
						status.Error = sweepCtx.Err().Error()
						batch[accountIndex] = status
						return
					}
					if _, refusal, resting := r.restingLogin(sweepCtx, sourceAccount); resting {
						status.showRefusal(refusal)
						batch[accountIndex] = status
						return
					}
					refreshed, refreshErr := source.RefreshAccount(sweepCtx, r.asks(source.Provider(), r.client), sourceAccount)
					r.noteCredResult(sourceAccount, refreshErr)
					if refreshErr != nil {
						status.notRenewed(refreshErr)
						batch[accountIndex] = status
						return
					}
					status.AuthValid = true
					r.replace(refreshed)
					if !hasUsage {
						status.PlanType = "subscription"
						batch[accountIndex] = status
						return
					}
					if status.showRead(readPage(refreshed)) {
						r.showUsageBeside(&status, refreshed)
					}
					status.QuotaUsageKnown = len(status.Windows) > 0
					batch[accountIndex] = status
				}()
			}
			accountWG.Wait()
			sourceBatches[sourceIndex] = batch
		}()
	}
	wg.Wait()
	promoteUsableClaudeStatus(out[claudeOffset:])
	for _, batch := range sourceBatches {
		out = append(out, batch...)
	}
	for _, status := range r.unreadableStatuses() {
		out = append(out, AccountUsageStatus{AccountStatus: status, CredentialRefused: true})
	}
	return out
}

// isContextErrorMessage matches the two context errors by their canonical
// text. A row has a string, and both messages are stable Go vocabulary; anything wrapping them keeps the phrase.
func isContextErrorMessage(message string) bool {
	return strings.Contains(message, context.Canceled.Error()) ||
		strings.Contains(message, context.DeadlineExceeded.Error())
}
