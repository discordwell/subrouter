package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

type usageWindowsEntry struct {
	windows []accounts.UsageWindow
	at      time.Time
	// orderAt is the request start of the newest accepted response. It is
	// separate from at because partial headers may retain an older bucket age.
	orderAt           time.Time
	supplementalFresh bool
	// pageTried is when this account's usage was last asked for at the provider,
	// zero for never in this process. Reply headers move at and not this one.
	pageTried time.Time
	// credentialKey binds an observation to the credential that produced it.
	// Account IDs survive re-login, so ID-only quota data cannot cross a
	// credential rotation.
	credentialKey string
}

// measuredAt is when the reading behind e started, the instant a score built
// from it may supersede exhaustion marks at (PATCHES §29.3b). A live fetch
// stamps at with its start. Passive reply headers (claude_response_evidence.go,
// upstream #544) stamp at with their arrival, for the cache TTL, but Anthropic
// measured them when it admitted the request, which orderAt (that request's
// start) bounds from above: a 429 marked while the request was in flight is
// newer than its headers and must outlive them.
func (e usageWindowsEntry) measuredAt() time.Time {
	if !e.orderAt.IsZero() && e.orderAt.Before(e.at) {
		return e.orderAt
	}
	return e.at
}

// A temporary upstream usage throttle has a short-lived, account-scoped
// failure cache. It stops status/score sweeps from repeating the same doomed
// call while normal inference routing continues immediately, even when an
// OAuth access token is refreshed.
type usageWindowsFailure struct {
	err     error
	at      time.Time
	retryAt time.Time
	// credentialKey identifies the credential that observed the throttle.
	// The hold is account-scoped across ordinary refreshes, but cleanup from
	// an older credential must not erase a newer credential's failure.
	credentialKey string
	// windows preserve provider-supplied reset metadata across the throttle
	// cache window so repeated status reads remain display-only.
	windows   []accounts.UsageWindow
	fetchedAt time.Time
}

// Used only if a provider reports 429 without a typed retry deadline.
const usageWindowsThrottleTTL = time.Minute

// usageWindowsThrottleUntil returns the provider deadline or the short
// fallback hold used when a 429 has no typed Retry-After value.
func usageWindowsThrottleUntil(err error, now time.Time) time.Time {
	if !usageWindowsIsThrottle(err) {
		return time.Time{}
	}
	var claudeThrottle *agentclaude.UsageThrottleError
	if errors.As(err, &claudeThrottle) && claudeThrottle.RetryAt.After(now) {
		return claudeThrottle.RetryAt
	}
	var codexThrottle *accounts.CodexUsageThrottleError
	if errors.As(err, &codexThrottle) && codexThrottle.RetryAt.After(now) {
		return codexThrottle.RetryAt
	}
	return now.Add(usageWindowsThrottleTTL)
}

// usageWindowsIsThrottle reports whether an error represents a telemetry
// throttle that should honor the provider's retry deadline.
func usageWindowsIsThrottle(err error) bool {
	return err != nil && saysThrottled.MatchString(err.Error())
}

const usageWindowsTTL = 2 * time.Minute
const usageWindowsLastGoodTTL = 15 * time.Minute

// claudeUsageThrottleActive checks the account-scoped telemetry hold without
// touching the provider, so routing can avoid another doomed quota request.
func (r *AccountRef) claudeUsageThrottleActive(account accounts.Account, now time.Time) bool {
	if r == nil || account.Provider != accounts.ProviderClaude {
		return false
	}
	key := usageWindowsFailureKey(account.ID + "\x00" + string(account.Provider))
	r.usageWindowsMu.Lock()
	failure, throttled := r.usageWindowsFailures[key]
	r.usageWindowsMu.Unlock()
	return throttled && now.Before(failure.retryAt)
}

// The questions of one token that go out about an account that waits for its limit.
const (
	loginQuestion  = "login"  // whether its login still works
	limitsQuestion = "limits" // what it has left, while its page puts everybody off
)

// claimQuestion allows a question about account once in every, counted over the
// workers: the next one goes on from what this one asked (askedAccount). Its usage page
// says as well whether a login works.
func (r *AccountRef) claimQuestion(account accounts.Account, question string, every time.Duration, now time.Time) bool {
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	key := pageKey(account, question)
	last := r.questions[key]
	if question == loginQuestion {
		last = lastOf(last, r.usageWindows[account.ID+"\x00"+string(account.Provider)].pageTried)
	}
	if now.Sub(last) < every {
		return false
	}
	if r.questions == nil {
		r.questions = map[string]time.Time{}
	}
	r.questions[key] = now
	return true
}

// fetchUsageWindowsCachedReason is the single path for reading an account's usage
// windows. Every consumer (scheduler scoring, the usage-status sweep,
// auto-switch) used to fetch live, and with many pooled accounts the combined
// rate tripped the upstream usage endpoints' per-IP limits, which then
// cascaded: failed fetches zeroed scores and made healthy accounts look
// exhausted. Fresh-within-TTL returns the cache; a transient fetch failure
// falls back to the last-known-good windows instead of erroring.
//
// The returned bool reports whether the windows are FRESH (a recent successful
// fetch) versus a STALE last-known-good fallback. Callers must not treat stale
// windows as a confident exhaustion signal: stale cooked data was overwriting
// healthy accounts' scores and routing traffic to dead accounts.
//
// servedOver is the error the live fetch returned when the windows are
// last-good, and nil when they are fresh or a cache hit. The usage sweep needs
// it -- a cut hidden behind last-good windows is still a cut, and must be
// published as one (sweep_cut), or the row is byte-for-byte a restarted peer's
// stale seed on the wire.
//
// measuredAt is when the returned windows were read upstream: the instant the
// fetch that produced them STARTED, so a cache hit reports its entry's age,
// not now. Scores built from these windows carry it (Score.MeasuredAt), and a
// 429 exhaustion mark set after it is newer than they are (PATCHES.md §29): a
// "fresh" cache hit up to usageWindowsTTL old is fresh enough to rank on, and
// far too old to prove a rejection that happened since is over.
func (r *AccountRef) fetchUsageWindowsCachedReason(ctx context.Context, client *http.Client, account accounts.Account) (windows []accounts.UsageWindow, fresh bool, measuredAt time.Time, servedOver error, err error) {
	read := r.readUsageWindowsCached(ctx, client, account)
	return read.windows, read.fresh, read.measuredAt, read.servedOver, read.err
}

// usageWindowsRead is one read of an account's usage windows through the
// cache.
type usageWindowsRead struct {
	windows []accounts.UsageWindow
	fresh   bool
	// measuredAt is when the read behind windows started (PATCHES §29).
	measuredAt time.Time
	// throttled is an active account-scoped usage-endpoint throttle.
	throttled bool
	// servedOver is the live fetch's error when windows are last-good.
	servedOver error
	err        error
}

func (r *AccountRef) readUsageWindowsCached(ctx context.Context, client *http.Client, account accounts.Account) usageWindowsRead {
	if r == nil {
		measuredAt := time.Now()
		windows, err := fetchAccountUsageWindowsLive(ctx, client, account)
		if err != nil {
			return usageWindowsRead{windows: windows, err: err}
		}
		return usageWindowsRead{windows: windows, fresh: true, measuredAt: measuredAt}
	}
	key := account.ID + "\x00" + string(account.Provider)
	credentialKey := usageWindowsCredentialKey(account)
	failureKey := usageWindowsFailureKey(key)
	now := time.Now()
	r.usageWindowsMu.Lock()
	entry, ok := r.usageWindows[key]
	entryMatchesCredential := ok && (entry.credentialKey == "" || entry.credentialKey == credentialKey)
	failure, throttled := r.usageWindowsFailures[failureKey]
	r.usageWindowsMu.Unlock()
	// What a start took from the disk is not fresh, and only a new reading helps. Claude's stands: its reply headers leave
	// such an entry too, and its pages refuse whoever asks for all of them at once.
	reading := entry.supplementalFresh || account.Provider == accounts.ProviderClaude
	if entryMatchesCredential && now.Sub(entry.at) < usageWindowsTTL && reading {
		windows := append([]accounts.UsageWindow(nil), entry.windows...)
		supplementalFresh := entry.supplementalFresh
		if account.Provider == accounts.ProviderClaude && account.AuthMode == accounts.AuthModeOAuth {
			if supplemental, _, ok := r.cachedClaudeSupplementalWithObservation(account, now); ok {
				windows = mergeUsageWindows(windows, supplemental)
				supplementalFresh = true
			}
		}
		cached := usageWindowsRead{windows: windows, fresh: supplementalFresh, measuredAt: entry.measuredAt()}
		if throttled && now.Before(failure.retryAt) || !entry.pageDue(account, now) {
			return cached
		}
		r.usageWindowsMu.Lock()
		if latest, ok := r.usageWindows[key]; ok {
			latest.pageTried = now
			r.usageWindows[key] = latest
		}
		r.usageWindowsMu.Unlock()
		_, _, readAt, err := r.fetchUsageWindowsShared(ctx, client, account, key)
		if err != nil && authLikeUsageError(err.Error()) {
			return usageWindowsRead{err: err}
		}
		r.usageWindowsMu.Lock()
		entry, ok := r.usageWindows[key]
		r.usageWindowsMu.Unlock()
		if err == nil && ok && entry.pageTried.Equal(readAt) {
			return r.readUsageWindowsCached(ctx, client, account)
		}
		return cached // the page is refused, and the answers have the meters
	}
	// A quota-status poll should never turn one upstream 429 into a storm of
	// identical follow-up 429s. No waiting: serve last-good or return the
	// already-known failure. Actual model requests use their normal route.
	if throttled && now.Before(failure.retryAt) {
		if entryMatchesCredential && now.Sub(entry.at) < usageWindowsLastGoodTTL {
			return usageWindowsRead{windows: append([]accounts.UsageWindow(nil), entry.windows...),
				measuredAt: entry.measuredAt(), throttled: true, servedOver: failure.err}
		}
		if len(failure.windows) > 0 {
			return usageWindowsRead{windows: append([]accounts.UsageWindow(nil), failure.windows...),
				measuredAt: failure.fetchedAt, throttled: true, servedOver: failure.err}
		}
		return usageWindowsRead{throttled: true, err: failure.err}
	}
	windows, supplementalFresh, fetchedAt, err := r.fetchUsageWindowsShared(ctx, client, account, key)
	if err == nil {
		r.usageWindowsMu.Lock()
		failure, throttled = r.usageWindowsFailures[failureKey]
		throttleActive := throttled && now.Before(failure.retryAt)
		r.usageWindowsMu.Unlock()
		read := usageWindowsRead{windows: windows, fresh: supplementalFresh, measuredAt: fetchedAt, throttled: throttleActive}
		if throttleActive && !supplementalFresh {
			// Reset metadata the provider attached to a throttled reply,
			// served as stale evidence: the read behind it still failed.
			read.servedOver = failure.err
		}
		return read
	}
	throttleActive := throttled && now.Before(failure.retryAt)
	if !authLikeUsageError(err.Error()) && entryMatchesCredential && now.Sub(entry.at) < usageWindowsLastGoodTTL {
		return usageWindowsRead{windows: append([]accounts.UsageWindow(nil), entry.windows...),
			measuredAt: entry.measuredAt(), throttled: throttleActive, servedOver: err}
	}
	return usageWindowsRead{throttled: throttleActive, err: err}
}

// pageDue reports a Claude account whose usage page is to be read although its
// answers keep its meters fresh. Only the page has the saved resets, and an
// account in use was never read again, so nobody knew its reset (PATCHES §167).
// A reading that names paid usage came from the page. One that doesn't is a
// setup token's, which has no page and no reset, or came from headers alone.
func (e usageWindowsEntry) pageDue(account accounts.Account, now time.Time) bool {
	if account.Provider != accounts.ProviderClaude || account.AuthMode != accounts.AuthModeOAuth || now.Sub(e.pageTried) < usageWindowsTTL {
		return false
	}
	return slices.ContainsFunc(e.windows, func(w accounts.UsageWindow) bool { return w.ExtraUsage != nil })
}

// usageWindowsFlight is one in-flight upstream usage fetch shared by every
// concurrent reader of the same account credential.
type usageWindowsFlight struct {
	done chan struct{}
	// started is when the fetch began: the measuredAt of everything it
	// returns (PATCHES §29: a 429 mark set while the fetch was in flight is
	// newer than its reading, so the reading must not clear it).
	started           time.Time
	epoch             uint64
	windows           []accounts.UsageWindow
	fetchedAt         time.Time
	supplementalFresh bool
	// resetStatus is the saved reset the same Claude usage answer carried
	// (PATCHES §46), nil when it carried none.
	resetStatus *agentclaude.ResetStatus
	err         error
}

// usageWindowsFailureKey identifies the upstream telemetry throttle by the
// logical account, rather than by its short-lived OAuth credential. Provider
// Retry-After applies to the subscription/account, so a normal token refresh
// must not create a new cache entry and immediately probe the same endpoint.
// The variadic argument keeps older in-package callers source-compatible while
// making it explicit that credential identity is not part of this cache key.
func usageWindowsFailureKey(cacheKey string, _ ...string) string {
	return cacheKey
}

// usageWindowsCredentialKey fences positive usage windows and in-flight
// results to the exact credential. A true re-login clears the account-wide
// failure key through invalidateReplacedAccountUsage, while a routine refresh
// keeps its active Retry-After deadline.
func usageWindowsCredentialKey(account accounts.Account) string {
	fingerprint := sha256.Sum256([]byte(account.CredentialIdentity()))
	return hex.EncodeToString(fingerprint[:])
}

// fetchUsageWindowsShared coalesces concurrent live fetches of one account's
// usage into a single upstream call (the score sweep and the status sweep
// overlap on every account), and records a success in the usage-window cache.
//
// The shared fetch runs on a context detached from whichever caller started
// it, which leaves it time for the end of an outdated request and for its own
// (readPage), so that caller disconnecting does not fail every other waiter (PATCHES §18: a caller's cancellation never
// poisons shared state). Each caller still stops waiting when its own context
// ends. It reads usage only: no token is refreshed here.
func (r *AccountRef) fetchUsageWindowsShared(ctx context.Context, client *http.Client, account accounts.Account, cacheKey string) ([]accounts.UsageWindow, bool, time.Time, error) {
	if err := r.usagePageRests(account); err != nil {
		return nil, false, time.Time{}, err
	}
	credentialKey := usageWindowsCredentialKey(account)
	r.usageWindowsMu.Lock()
	epoch := r.usageEpochLocked(cacheKey)
	flightKey := cacheKey + "\x00" + credentialKey + "\x00" + strconv.FormatUint(epoch, 10)
	failureKey := usageWindowsFailureKey(cacheKey)
	flight, joined := r.usageWindowsFlights[flightKey]
	if !joined {
		// A completed flight can remove itself just before a concurrent caller
		// reaches this point. Recheck the account-scoped throttle while still
		// holding the same lock so that caller cannot start a duplicate request.
		if failure, throttled := r.usageWindowsFailures[failureKey]; throttled && time.Now().Before(failure.retryAt) {
			windows := append([]accounts.UsageWindow(nil), failure.windows...)
			fetchedAt := failure.fetchedAt
			r.usageWindowsMu.Unlock()
			if len(windows) > 0 {
				return windows, false, fetchedAt, nil
			}
			return nil, false, time.Time{}, failure.err
		}
		flight = &usageWindowsFlight{done: make(chan struct{}), epoch: epoch, started: time.Now()}
		if r.usageWindowsFlights == nil {
			r.usageWindowsFlights = map[string]*usageWindowsFlight{}
		}
		r.usageWindowsFlights[flightKey] = flight
		if r.usageWindowsLatest == nil {
			r.usageWindowsLatest = map[string]string{}
		}
		r.usageWindowsLatest[cacheKey] = flightKey
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*accounts.UsagePageTimeout)
		done := r.hold()
		go func() {
			defer done()
			defer cancel()
			defer func() {
				if recovered := recover(); recovered != nil {
					flight.windows, flight.resetStatus, flight.err = nil, nil, fmt.Errorf("usage fetch panicked: %v", recovered)
				}
				var persistedFailure *usageWindowsFailure
				var clearPersistedFailure bool
				var blockRead *accounts.ComplimentaryResetInfo
				r.usageWindowsMu.Lock()
				now := time.Now()
				// Expire old account failures whenever a live fetch completes.
				for key, failure := range r.usageWindowsFailures {
					if !now.Before(failure.retryAt) {
						delete(r.usageWindowsFailures, key)
					}
				}
				latest := r.usageWindowsLatest[cacheKey] == flightKey
				if flight.err == nil {
					// The reading is as old as the fetch's start, not its
					// end (PATCHES §29).
					flight.fetchedAt = flight.started
					if flight.epoch == r.usageEpochLocked(cacheKey) && latest {
						if r.usageWindows == nil {
							r.usageWindows = map[string]usageWindowsEntry{}
						}
						entry := usageWindowsEntry{
							windows: append([]accounts.UsageWindow(nil), flight.windows...), at: flight.fetchedAt,
							supplementalFresh: flight.supplementalFresh, credentialKey: credentialKey, pageTried: flight.started,
						}
						r.usageWindows[cacheKey] = entry
						blockRead = r.keepClaudeResets(account.ID, account.Token, flight.resetStatus, flight.windows, flight.started)
						delete(r.claudeDoubts, cacheKey)
						// None begins in a pause, so one that is there now was drawn
						// after this question went out, and stands.
						_, paused := r.usageWindowsFailures[failureKey]
						clearPersistedFailure = !paused
					}
				} else if usageWindowsIsThrottle(flight.err) && flight.epoch == r.usageEpochLocked(cacheKey) && latest {
					var throttle *agentclaude.UsageThrottleError
					if errors.As(flight.err, &throttle) && len(throttle.Windows) > 0 {
						flight.fetchedAt = flight.started
					}
					if r.usageWindowsFailures == nil {
						r.usageWindowsFailures = map[string]usageWindowsFailure{}
					}
					failure := usageWindowsFailure{
						err: flight.err, at: now, retryAt: usageWindowsThrottleUntil(flight.err, now),
						credentialKey: credentialKey,
					}
					if errors.As(flight.err, &throttle) && len(throttle.Windows) > 0 {
						failure.windows = append([]accounts.UsageWindow(nil), throttle.Windows...)
						failure.fetchedAt = flight.fetchedAt
					}
					r.usageWindowsFailures[failureKey] = failure
					persistedFailure = &failure
				}
				// Before the waiters wake: the row they build from this read
				// carries its block, not the one a claim left (§102.1). And
				// before the flight leaves the map: a read that finds no
				// flight finds the block read (§102.2's follow-up).
				r.noteResetBlockRead(account.Provider, account.ID, blockRead, flight.started, blockReadPathOf(fetchCtx))
				if r.usageWindowsFlights[flightKey] == flight {
					delete(r.usageWindowsFlights, flightKey)
				}
				r.usageWindowsMu.Unlock()
				if persistedFailure != nil {
					r.persistUsageThrottleState(cacheKey, *persistedFailure)
				} else if clearPersistedFailure {
					r.clearUsageThrottleState(cacheKey)
				}
				close(flight.done)
			}()
			flight.windows, flight.resetStatus, flight.supplementalFresh, flight.started, flight.err = r.fetchAccountUsageLive(fetchCtx, accounts.Patient(client), account)
		}()
	}
	r.usageWindowsMu.Unlock()
	select {
	case <-flight.done:
		if flight.err != nil {
			var throttle *agentclaude.UsageThrottleError
			if errors.As(flight.err, &throttle) && len(throttle.Windows) > 0 {
				// The provider supplied authoritative reset metadata on a
				// throttled telemetry response. Publish it as stale evidence while
				// retaining the account-scoped failure cache.
				return append([]accounts.UsageWindow(nil), throttle.Windows...), false, flight.fetchedAt, nil
			}
			return nil, false, time.Time{}, flight.err
		}
		return append([]accounts.UsageWindow(nil), flight.windows...), flight.supplementalFresh, flight.fetchedAt, nil
	case <-ctx.Done():
		return nil, false, time.Time{}, ctx.Err()
	}
}

// forgetUsageWindows drops account's cached usage read, so the next read of
// it is live.
func (r *AccountRef) forgetUsageWindows(account accounts.Account) {
	if r == nil {
		return
	}
	r.outdatePages(account)
	key := account.ID + "\x00" + string(account.Provider)
	r.usageWindowsMu.Lock()
	delete(r.usageWindows, key)
	delete(r.claudeDoubts, key)
	// A fetch already in flight started before whatever made this read stale
	// (a claimed reset): the next read must not join it, and it must not
	// publish over that read. Advancing the epoch of this account gives the next
	// read a flight of its own and keeps the old flight's answer out of the cache.
	// The reads of the other accounts that are under way stand.
	if r.usageWindowsForgotten == nil {
		r.usageWindowsForgotten = map[string]uint64{}
	}
	r.usageWindowsForgotten[key]++
	r.usageWindowsMu.Unlock()
}

// usageEpochLocked says which reads of the account with key are not outdated: those that
// began under it. The caller holds usageWindowsMu.
func (r *AccountRef) usageEpochLocked(key string) uint64 {
	return r.usageWindowsEpoch + r.usageWindowsForgotten[key]
}

func cloneResetInfo(info *accounts.ComplimentaryResetInfo) *accounts.ComplimentaryResetInfo {
	if info == nil {
		return nil
	}
	out := *info
	out.Clears = append([]string(nil), info.Clears...)
	return &out
}
