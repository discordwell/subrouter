package proxy

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

const (
	// Retry-After bounds for a full queue. The queue drains in seconds, so a
	// client told to wait longer idles needlessly, and one told 0 burns its
	// retry attempts against the same full queue.
	minAdmissionRetryAfter = 1
	maxAdmissionRetryAfter = 5
)

var errAdmissionQueueFull = errors.New("upstream admission queue is full")

// errAdmissionPaused rejects a new attempt on an account whose bucket is
// paused for longer than admissionPauseWaitMax. A Claude 429 pauses the
// bucket until the quota reset, which can be hours away: queueing behind that
// held requests until the client gave up and then answered 503 for every
// request once the queue filled (2026-10-14: 1,393 rejections in 19 minutes
// on one account while other accounts had room). Rejecting fast lets the
// caller fail over to another account instead.
var errAdmissionPaused = errors.New("upstream account is paused after a rate limit")

// admissionPauseWaitMax is the longest pause a new attempt still waits out in
// the queue. A bare 429 without a reset pauses for a second; that is cheaper
// to wait than to move a session and lose its prompt cache.
const admissionPauseWaitMax = 5 * time.Second

// admissionQuotaPauseMax bounds the pause a Claude quota rejection sets.
// Upstream #589 paused the bucket until the quota reset the 429 named (days,
// for a 7d rejection), and only time ended it. In this fork the quota hold is
// the scheduler's exhaustion mark, set from the same 429: a reading taken
// after the 429 ends it early (PATCHES §29.3b) and a reset claim clears it
// (§46.4), and neither reached this pause, so a reset account was refused
// locally on every attempt until the old reset. The pause stays long enough
// to turn the burst away (past admissionPauseWaitMax, queued and new attempts
// fail over at once); holding the account out longer is the scheduler's job.
// A transient throttle's Retry-After is still honoured as given (#645): no
// scheduler mark stands behind it.
const admissionQuotaPauseMax = time.Minute

// refusalRest is how long an account rests after a refusal that names no time.
const refusalRest = time.Second

// Reopen a transiently throttled bucket gradually, rather than sending the
// entire queued burst as soon as its cooldown expires: 1, 2, 4, then the
// normal limit, one second apart. Time, rather than a successful response,
// bounds recovery so a cancelled request or a long stream cannot wedge it.
const admissionRecoveryStep = time.Second

// admissionRejected reports a limiter rejection that another account could
// serve: the queue is full or the account is paused.
func admissionRejected(err error) bool {
	return errors.Is(err, errAdmissionQueueFull) || errors.Is(err, errAdmissionPaused)
}

// subrouterReasonHeader names why subrouter itself answered a request.
const subrouterReasonHeader = relay.ReasonHeader

// admissionReasonQueueFull is the X-Subrouter-Reason for a full admission
// queue, so a client or operator can tell it from an upstream 503.
const admissionReasonQueueFull = "admission_queue_full"

// admissionQueueFullError is errAdmissionQueueFull with the wait the queue
// implies, so the 503 can carry a Retry-After.
type admissionQueueFullError struct {
	retryAfterSeconds int
}

func (e admissionQueueFullError) Error() string { return errAdmissionQueueFull.Error() }

func (e admissionQueueFullError) Is(target error) bool { return target == errAdmissionQueueFull }

// admissionRetryAfterSeconds is the Retry-After for err, or 0 when err is not
// a full admission queue.
func admissionRetryAfterSeconds(err error) int {
	var full admissionQueueFullError
	if errors.As(err, &full) {
		return full.retryAfterSeconds
	}
	if errors.Is(err, errAdmissionQueueFull) {
		return minAdmissionRetryAfter
	}
	return 0
}

// admissionReasonPaused is the X-Subrouter-Reason for an account paused by a
// rate limit when no other account could take the request.
const admissionReasonPaused = relay.ReasonPaused

// writeAdmissionRejected answers a request the admission gate turned away
// after failover found no other account: a full queue, or a long pause.
func writeAdmissionRejected(w http.ResponseWriter, err error, seconds int64) {
	reason, why := admissionReasonQueueFull, errAdmissionQueueFull.Error()
	if errors.Is(err, errAdmissionPaused) {
		reason, why = admissionReasonPaused, errAdmissionPaused.Error()
	}
	if seconds < int64(DefaultClientRetryAfterMax/time.Second) { // at the most that anybody is told, it can take longer
		why += fmt.Sprintf(" (retry after %ds)", seconds)
	}
	w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	w.Header().Set(subrouterReasonHeader, reason)
	http.Error(w, why, http.StatusServiceUnavailable)
}

// pauses is when each account of provider may use model again, of those whose
// pause ends after since. An empty model is any. A spent Claude window is no
// pause, though the gate rests it for a minute (admissionQuotaPauseMax).
func (a *admissionControl) pauses(provider accounts.Provider, model string, since time.Time) map[string]time.Time {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]time.Time{}
	for key, bucket := range a.buckets {
		if key.provider == provider && (model == "" || key.model == model) && (bucket.recoverSlowly || provider != accounts.ProviderClaude) &&
			bucket.pausedTil.After(since) && bucket.pausedTil.After(out[key.account]) {
			out[key.account] = bucket.pausedTil
		}
	}
	return out
}

// pauseEnds is when the first account may take a turn on model again, or only
// that one. An account that no turn without a pin gets is none, and nor is a
// spent one, whose pause can end long before its window does. A pause that ended
// after since, while this turn asked elsewhere, counts as over. With none it is
// an hour, longer than anybody waits.
func (s Server) pauseEnds(provider accounts.Provider, model, only string, since time.Time) time.Time {
	provider = schedulerAccountProvider(provider)
	first, scheduler := time.Now().Add(time.Hour), s.selectionScheduler(model, "")
	for id, until := range s.admissionGate().pauses(provider, model, since) {
		if (only == id || only == "" && !scheduler.PinOnly(provider, id)) && !scheduler.Evicted(provider, id) && until.Before(first) {
			first = until
		}
	}
	return first
}

// notePause marks a turn as one to run again when the pause ends, and returns
// what a client is told that is not held. The wait that a client may be told, a
// minute at most (PATCHES §78), is the wait we do for it. Only a turn waits: a
// few hundred counts of tokens would take every place of the hold.
func (s Server) notePause(r *http.Request, provider accounts.Provider, mark holdMark, until time.Time) (seconds int64) {
	if poolModelTurnRequest(provider, r) && time.Until(until) <= DefaultClientRetryAfterMax {
		mark.reason, mark.until = admissionReasonPaused, until
		noteHoldable(r.Context(), mark)
	}
	return s.clientRetryAfter(r, ceilSeconds(time.Until(until)))
}

type admissionKey struct {
	provider accounts.Provider
	account  string
	model    string
}

type admissionWaiter struct {
	ready    chan struct{}
	queuedAt time.Time
	// rejected is set under the control mutex before ready is closed when a
	// long pause turns the waiter away instead of granting it a slot.
	rejected bool
	who      admissionSessionKey
}

// admissionSessionKey names the client session a physical attempt belongs
// to. A session fanning out (subagents, workflows) shares one id, so its
// attempts are the ones that pile onto one sticky account.
type admissionSessionKey struct {
	agent   string
	session string
}

// admissionSession is what one session has running at the gates now, the
// account that took its last turn, and what became of its turns so far.
type admissionSession struct {
	active, peak int
	account      string
	// spilled is how many turns went to another account for want of room.
	served, blocked, spilled uint64
	lastSeen                 time.Time
}

const (
	// admissionSessionIdle is how long a session that runs nothing is still
	// shown, so a fan-out that has just ended can be looked at.
	admissionSessionIdle = 15 * time.Minute
	// admissionSessionMax bounds how many are kept, of those that run nothing.
	admissionSessionMax = 1024
	// admissionSessionTop is how many the traffic page shows.
	admissionSessionTop = 20
)

type admissionBucket struct {
	// limit is how many requests the bucket admits at once outside a pause at
	// most (admissionLimits.limitFor). found is how many it was found to take at
	// refused, the last "too many at once", zero while none came, and lowered when
	// that fell last (admission_tune.go).
	limit     int
	found     int
	refused   time.Time
	lowered   time.Time
	active    int
	waiters   []*admissionWaiter
	pausedTil time.Time
	// changed wakes waiters that queued before a pause was applied, so they
	// arm an expiry timer even if every active stream closes during the pause.
	changed chan struct{}
	// recoverSlowly applies only after "too many at once" (tooManyAtOnce). The ramp starts
	// at pausedTil, so another throttle restarts it without shortening a pause.
	recoverSlowly bool
	served        uint64
	blocked       uint64
	throttled     uint64
}

// admissionControl is the controller-wide physical-attempt gate. It is
// intentionally process-local: a controller owns one credential pool and all
// clients enter through this process. The lease spans response-body lifetime,
// just like SchedulerRef's in-flight count.
type admissionControl struct {
	mu sync.Mutex
	// limits sizes every bucket (admission_limits.go). A bucket copies its
	// limit when it is created and whenever limits change.
	limits  admissionLimits
	buckets map[admissionKey]*admissionBucket
	// sessions holds those with a request running, and others for a while.
	sessions        map[admissionSessionKey]*admissionSession
	sessionsCleared time.Time
	// logger takes limit changes and pauses; unset is slog.Default().
	logger atomic.Pointer[slog.Logger]
	// caps is how many sessions each account was found to take
	// (session_cap.go).
	caps sessionCaps
}

type admissionLease struct {
	control *admissionControl
	key     admissionKey
	who     admissionSessionKey
	once    sync.Once
}

type admissionKeySnapshot struct {
	Provider       accounts.Provider `json:"provider"`
	AccountHash    string            `json:"account_hash"`
	Model          string            `json:"model"`
	Limit          int               `json:"limit"`
	EffectiveLimit int               `json:"effective_limit"`
	Active         int               `json:"active"`
	Queued         int               `json:"queued"`
	Served         uint64            `json:"served"`
	Blocked        uint64            `json:"blocked"`
	Throttled      uint64            `json:"throttled"`
	PausedUntil    string            `json:"paused_until,omitempty"`
	// Closed: at least the closed queue waits (admissionControl.closed).
	Closed bool `json:"closed,omitempty"`
}

// admissionLimitLocked returns the concurrency allowed now and the next time
// that limit increases. Every admission path uses this under a.mu, including
// spill reservations; waiters also wake on each boundary without an upstream
// response having to complete first.
func (a *admissionControl) admissionLimitLocked(bucket *admissionBucket, now time.Time) (int, time.Time) {
	if bucket.pausedTil.After(now) {
		return 0, bucket.pausedTil
	}
	most, rises := bucket.takes(now)
	if !bucket.recoverSlowly {
		return most, rises
	}
	limit := min(1, most)
	elapsed := now.Sub(bucket.pausedTil)
	for elapsed >= admissionRecoveryStep && limit < most {
		limit = min(most, limit*2)
		elapsed -= admissionRecoveryStep
	}
	if limit >= most {
		return most, rises
	}
	return limit, now.Add(admissionRecoveryStep - elapsed)
}

// admissionSessionSnapshot is a session at the gates. The page shows the
// beginning of its id alone: enough to find it in the log, and too little to
// send turns as it.
type admissionSessionSnapshot struct {
	Agent         string `json:"agent"`
	SessionPrefix string `json:"session_prefix"`
	Active        int    `json:"active"`
	Queued        int    `json:"queued"`
	Peak          int    `json:"peak"`
	Served        uint64 `json:"served"`
	Blocked       uint64 `json:"blocked"`
	Spilled       uint64 `json:"spilled"`
	AccountHash   string `json:"account_hash,omitempty"`
	LastSeen      string `json:"last_seen"`
}

type admissionSnapshot struct {
	Limit       int `json:"limit"`
	Queue       int `json:"queue"`
	SpillQueue  int `json:"spill_queue"`
	ClosedQueue int `json:"closed_queue"`
	// PerAccount is keyed by account hash, like Accounts.
	PerAccount map[string]int         `json:"per_account,omitempty"`
	Accounts   []admissionKeySnapshot `json:"accounts,omitempty"`
	// Sessions is the busiest ones.
	Sessions []admissionSessionSnapshot `json:"sessions,omitempty"`
}

func newAdmissionControl() *admissionControl {
	return &admissionControl{
		limits:   defaultAdmissionLimits(),
		buckets:  make(map[admissionKey]*admissionBucket),
		sessions: make(map[admissionSessionKey]*admissionSession),
	}
}

func (a *admissionControl) log() *slog.Logger {
	if logger := a.logger.Load(); logger != nil {
		return logger
	}
	return slog.Default()
}

func (a *admissionControl) setLogger(logger *slog.Logger) {
	a.logger.Store(logger)
}

func (a *admissionControl) bucketLocked(key admissionKey) *admissionBucket {
	bucket := a.buckets[key]
	if bucket == nil {
		bucket = &admissionBucket{limit: a.limits.limitFor(key)}
		a.buckets[key] = bucket
	}
	if bucket.changed == nil {
		bucket.changed = make(chan struct{})
	}
	return bucket
}

// grantLocked starts one attempt of who on key.
func (a *admissionControl) grantLocked(key admissionKey, bucket *admissionBucket, who admissionSessionKey) {
	bucket.active++
	bucket.served++
	entry := a.sessionLocked(who)
	entry.active++
	entry.served++
	entry.account = key.account
	entry.peak = max(entry.peak, entry.active)
}

// sessionLocked is what is known of who, begun anew if that is nothing. A
// request without a session has nothing that stays.
func (a *admissionControl) sessionLocked(who admissionSessionKey) *admissionSession {
	entry, now := a.sessions[who], time.Now()
	if entry == nil {
		entry = &admissionSession{}
		if who.session != "" {
			a.clearSessionsLocked(now)
			a.sessions[who] = entry
		}
	}
	entry.lastSeen = now
	return entry
}

// clearSessionsLocked drops what is no longer shown, and the longest idle
// session when there are too many.
func (a *admissionControl) clearSessionsLocked(now time.Time) {
	if len(a.sessions) < admissionSessionMax && now.Sub(a.sessionsCleared) < time.Minute {
		return
	}
	a.sessionsCleared = now
	oldest := now
	var idle admissionSessionKey
	for who, entry := range a.sessions {
		switch {
		case entry.active > 0:
		case now.Sub(entry.lastSeen) > admissionSessionIdle:
			delete(a.sessions, who)
		case entry.lastSeen.Before(oldest):
			idle, oldest = who, entry.lastSeen
		}
	}
	if len(a.sessions) >= admissionSessionMax {
		delete(a.sessions, idle)
	}
}

// waitingLocked is how many turns of each session wait at a gate.
func (a *admissionControl) waitingLocked() map[admissionSessionKey]int {
	waiting := map[admissionSessionKey]int{}
	for _, bucket := range a.buckets {
		for _, waiter := range bucket.waiters {
			waiting[waiter.who]++
		}
	}
	return waiting
}

// noteSpill counts a turn of who that went to another account for want of room.
func (a *admissionControl) noteSpill(who admissionSessionKey) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionLocked(who).spilled++
}

// acquireFor waits for a place on key for one attempt of who.
func (a *admissionControl) acquireFor(ctx context.Context, key admissionKey, who admissionSessionKey) (*admissionLease, error) {
	if a == nil || key.account == "" {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var waiter *admissionWaiter
	for {
		now := time.Now()
		a.mu.Lock()
		bucket := a.bucketLocked(key)
		limit, nextWake := a.admissionLimitLocked(bucket, now)
		if waiter == nil && len(bucket.waiters) == 0 && bucket.active < limit {
			a.grantLocked(key, bucket, who)
			a.mu.Unlock()
			return &admissionLease{control: a, key: key, who: who}, nil
		}
		if waiter != nil && len(bucket.waiters) > 0 && bucket.waiters[0] == waiter &&
			bucket.active < limit {
			copy(bucket.waiters, bucket.waiters[1:])
			bucket.waiters = bucket.waiters[:len(bucket.waiters)-1]
			a.grantLocked(key, bucket, who)
			a.wakeLocked(key, bucket, now)
			a.mu.Unlock()
			return &admissionLease{control: a, key: key, who: who}, nil
		}
		if waiter == nil {
			if bucket.pausedTil.Sub(now) > admissionPauseWaitMax {
				bucket.blocked++
				a.mu.Unlock()
				return nil, errAdmissionPaused
			}
			if len(bucket.waiters) >= a.limits.Queue {
				bucket.blocked++
				a.sessionLocked(who).blocked++
				retryAfter := retryAfterFor(len(bucket.waiters), limit)
				a.mu.Unlock()
				return nil, admissionQueueFullError{retryAfterSeconds: retryAfter}
			}
			waiter = &admissionWaiter{ready: make(chan struct{}), queuedAt: now, who: who}
			bucket.waiters = append(bucket.waiters, waiter)
			entry := a.sessionLocked(who)
			entry.peak = max(entry.peak, entry.active+a.waitingLocked()[who])
		}
		changed := bucket.changed
		a.mu.Unlock()

		var timer <-chan time.Time
		var stop func()
		if !nextWake.IsZero() {
			t := time.NewTimer(time.Until(nextWake))
			timer = t.C
			stop = func() { t.Stop() }
		}
		select {
		case <-waiter.ready:
			if stop != nil {
				stop()
			}
			if waiter.rejected {
				return nil, errAdmissionPaused
			}
			return &admissionLease{control: a, key: key, who: who}, nil
		case <-ctx.Done():
			if stop != nil {
				stop()
			}
			if !a.cancelWaiter(key, waiter) {
				// A release or a long pause already took this waiter. Return the
				// slot only if it was granted; a rejected waiter holds none.
				a.mu.Lock()
				rejected := waiter.rejected
				a.mu.Unlock()
				if !rejected {
					a.release(key, who)
				}
			}
			return nil, ctx.Err()
		case <-timer:
			// Re-check both the pause and recovery ramp in FIFO order.
		case <-changed:
			if stop != nil {
				stop()
			}
			// The deadline changed after this request queued. Arm the new
			// timer even when no response remains in flight to wake us.
		}
	}
}

// retryAfterFor estimates how long a full queue takes to drain: one
// second per limit-sized batch ahead, clamped to a range clients honor.
func retryAfterFor(waiting, limit int) int {
	limit = max(limit, 1)
	return min(max((waiting+limit-1)/limit, minAdmissionRetryAfter), maxAdmissionRetryAfter)
}

// warmGateWait is how long a turn waits for the account that has its chat cached. Waiting
// costs no tokens, and elsewhere the turn writes the whole chat anew, at 12 to 20 times
// the price of reading it here. But a cache can end after five minutes, and Claude Code
// gives up a turn that has heard nothing for three.
const warmGateWait = 2 * time.Minute

// shouldSpill reports whether a new request for key is better placed on another
// account: a warm one, whose chat is cached here, once the first in the queue has waited
// for warmGateWait, which is about what it would wait itself, and any other behind
// SpillQueue.
func (a *admissionControl) shouldSpill(key admissionKey, warm bool) bool {
	if a == nil || key.account == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket := a.buckets[key]
	if a.limits.SpillQueue <= 0 || bucket == nil || len(bucket.waiters) == 0 {
		return false
	}
	if warm {
		return time.Since(bucket.waiters[0].queuedAt) >= warmGateWait
	}
	return len(bucket.waiters) >= a.limits.SpillQueue
}

// tryAcquire admits a request on key only if it can start now. A spill
// reserves its target this way, under the same lock that counts the slot,
// so concurrent spillers see each other and spread out instead of all
// picking the one account that looked free.
func (a *admissionControl) tryAcquire(key admissionKey, who admissionSessionKey) (*admissionLease, bool) {
	if a == nil || key.account == "" {
		return nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	bucket := a.bucketLocked(key)
	limit, _ := a.admissionLimitLocked(bucket, now)
	if len(bucket.waiters) > 0 || bucket.active >= limit {
		return nil, false
	}
	a.grantLocked(key, bucket, who)
	return &admissionLease{control: a, key: key, who: who}, true
}

// freeLoad reports whether key would admit a request immediately, and how
// many requests it is already serving, for picking the least-loaded account.
func (a *admissionControl) freeLoad(key admissionKey) (free bool, load int) {
	if a == nil || key.account == "" {
		return false, 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket := a.buckets[key]
	if bucket == nil {
		return true, 0
	}
	limit, _ := a.admissionLimitLocked(bucket, time.Now())
	free = len(bucket.waiters) == 0 && bucket.active < limit
	return free, bucket.active + len(bucket.waiters)
}

func (a *admissionControl) cancelWaiter(key admissionKey, waiter *admissionWaiter) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket := a.buckets[key]
	if bucket == nil {
		return false
	}
	for i, candidate := range bucket.waiters {
		if candidate == waiter {
			copy(bucket.waiters[i:], bucket.waiters[i+1:])
			bucket.waiters = bucket.waiters[:len(bucket.waiters)-1]
			a.wakeLocked(key, bucket, time.Now())
			return true
		}
	}
	return false
}

func (a *admissionControl) release(key admissionKey, who admissionSessionKey) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if entry := a.sessions[who]; entry != nil && entry.active > 0 {
		entry.active--
		entry.lastSeen = time.Now()
	}
	bucket := a.buckets[key]
	if bucket == nil {
		return
	}
	if bucket.active > 0 {
		bucket.active--
	}
	a.wakeLocked(key, bucket, time.Now())
}

func (a *admissionControl) wakeLocked(key admissionKey, bucket *admissionBucket, now time.Time) {
	limit, _ := a.admissionLimitLocked(bucket, now)
	for bucket.active < limit && len(bucket.waiters) > 0 {
		waiter := bucket.waiters[0]
		copy(bucket.waiters, bucket.waiters[1:])
		bucket.waiters = bucket.waiters[:len(bucket.waiters)-1]
		a.grantLocked(key, bucket, waiter.who)
		close(waiter.ready)
	}
}

func (a *admissionControl) pauseWithRecovery(key admissionKey, until time.Time, recoverSlowly bool) {
	if a == nil || until.IsZero() {
		return
	}
	a.mu.Lock()
	bucket := a.bucketLocked(key)
	bucket.throttled++
	now := time.Now()
	begins := !bucket.pausedTil.After(now) && until.After(now)
	if until.After(bucket.pausedTil) {
		bucket.pausedTil = until.Round(0) // wall time, since the other clock stands still while a Mac sleeps
		bucket.recoverSlowly = recoverSlowly
	} else if !recoverSlowly {
		// A shorter transient hint cannot change an authoritative quota
		// pause into transient recovery. A quota response still wins when
		// its deadline is shorter than an existing transient pause.
		bucket.recoverSlowly = false
	}
	// Requests already queued would otherwise sit out the whole pause. Turn
	// them away like new attempts so their callers can fail over.
	if bucket.pausedTil.Sub(now) > admissionPauseWaitMax {
		for _, waiter := range bucket.waiters {
			waiter.rejected = true
			close(waiter.ready)
		}
		bucket.blocked += uint64(len(bucket.waiters))
		bucket.waiters = nil
	}
	close(bucket.changed)
	bucket.changed = make(chan struct{})
	running := bucket.active
	a.mu.Unlock()
	if begins {
		a.log().Info("an account rests after a refusal", "provider", key.provider, "account", key.account, "model", key.model,
			"seconds", ceilSeconds(until.Sub(now)), "comes_back_slowly", recoverSlowly, "running", running)
	}
}

// observe reads the answer to a turn on key, whoever the provider is. An account that refused it rests until the time that it named,
// and one that runs too many at once starts slowly after that. It reports whether it said the latter.
func (a *admissionControl) observe(key admissionKey, response *http.Response, now time.Time) (tooMany bool) {
	if a == nil {
		return false
	}
	if tooMany = tooManyAtOnce(key.provider, response, key.model); !tooMany && response.StatusCode != http.StatusTooManyRequests {
		return false
	}
	until := retryAfterExpiry(response.Header, now)
	if claudeResponseRejectedForPool(response.Header, key.model) {
		until = claudeExhaustionExpiryForPool(response.Header, now, key.model)
		if limit := now.Add(admissionQuotaPauseMax); until.After(limit) {
			until = limit
		}
	}
	if until.IsZero() {
		until = now.Add(refusalRest)
	}
	a.pauseWithRecovery(key, until, tooMany)
	return tooMany
}

// admissionGate is the server's admission gate, or the one its account ref
// shares when this Server copy was never normalized; nil when neither exists.
func (s Server) admissionGate() *admissionControl {
	if s.admission != nil {
		return s.admission
	}
	if s.AccountRef != nil {
		return s.AccountRef.admission.Load()
	}
	return nil
}

// clearAccount ends every admission pause on accountID (each pool model of
// it), for an account whose limit was just reset: a Claude reset claim
// (afterClaudeReset) or a redeemed Codex rate-limit reset. The scheduler's
// marks are cleared there too; a pause left behind refused the reset account
// locally until it ran out (a Codex 429's Retry-After is not capped).
func (a *admissionControl) clearAccount(provider accounts.Provider, accountID string) {
	if a == nil || accountID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for key, bucket := range a.buckets {
		if key.provider != provider || key.account != accountID || !bucket.pausedTil.After(now) {
			continue
		}
		bucket.pausedTil = time.Time{}
		bucket.recoverSlowly = false
		close(bucket.changed)
		bucket.changed = make(chan struct{})
		a.wakeLocked(key, bucket, now)
	}
}

// paused reports whether an account/model is in an admission cooldown. It is
// deliberately separate from SchedulerRef's quota overlays: transient Claude
// throttles must not appear as exhausted in status or score snapshots.
func (a *admissionControl) paused(key admissionKey, now time.Time) bool {
	if a == nil || key.account == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket := a.buckets[key]
	return bucket != nil && bucket.pausedTil.After(now)
}

// observe reads the answer to the leased attempt. A throttle of a Claude request that
// names no session is about that request and not the account: in the 60 hours to
// 2026-12-22T05:33Z every one logged was such, refused by every account it tried
// while those accounts served hundreds of others (PATCHES §156.1).
func (l *admissionLease) observe(response *http.Response, now time.Time) {
	if l.key.provider == accounts.ProviderClaude && session.Unnamed(l.who.session) && !claudeResponseRejectedForPool(response.Header, l.key.model) {
		return
	}
	if l.control.observe(l.key, response, now) {
		l.control.refuse(l.key, now)
		l.control.noteRefusal(l.key, l.who, now)
	}
}

func (l *admissionLease) release() {
	if l == nil || l.control == nil {
		return
	}
	l.once.Do(func() { l.control.release(l.key, l.who) })
}

func (a *admissionControl) snapshot() admissionSnapshot {
	if a == nil {
		return admissionSnapshot{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := admissionSnapshot{
		Limit:       a.limits.Limit,
		Queue:       a.limits.Queue,
		SpillQueue:  a.limits.SpillQueue,
		ClosedQueue: a.limits.ClosedQueue,
	}
	for account, limit := range a.limits.PerAccount {
		if out.PerAccount == nil {
			out.PerAccount = make(map[string]int, len(a.limits.PerAccount))
		}
		out.PerAccount[admissionAccountHash(account)] = limit
	}
	now := time.Now()
	for key, bucket := range a.buckets {
		limit, _ := a.admissionLimitLocked(bucket, now)
		takes, _ := bucket.takes(now)
		entry := admissionKeySnapshot{
			Provider:       key.provider,
			AccountHash:    admissionAccountHash(key.account),
			Model:          key.model,
			Limit:          takes,
			EffectiveLimit: limit,
			Active:         bucket.active,
			Queued:         len(bucket.waiters),
			Served:         bucket.served,
			Blocked:        bucket.blocked,
			Throttled:      bucket.throttled,
			Closed:         a.closedLocked(bucket),
		}
		if bucket.pausedTil.After(now) {
			entry.PausedUntil = bucket.pausedTil.UTC().Format(time.RFC3339)
		}
		out.Accounts = append(out.Accounts, entry)
	}
	waiting := a.waitingLocked()
	for who, entry := range a.sessions {
		if entry.active+waiting[who] == 0 && now.Sub(entry.lastSeen) > admissionSessionIdle {
			continue
		}
		shown := admissionSessionSnapshot{Agent: who.agent, SessionPrefix: who.session[:min(len(who.session), 8)], Active: entry.active, Queued: waiting[who],
			Peak: entry.peak, Served: entry.served, Blocked: entry.blocked, Spilled: entry.spilled, LastSeen: entry.lastSeen.UTC().Format(time.RFC3339)}
		if entry.account != "" {
			shown.AccountHash = admissionAccountHash(entry.account)
		}
		out.Sessions = append(out.Sessions, shown)
	}
	slices.SortFunc(out.Sessions, func(a, b admissionSessionSnapshot) int {
		return cmp.Or(cmp.Compare(b.Active+b.Queued, a.Active+a.Queued), cmp.Compare(b.Peak, a.Peak), cmp.Compare(a.SessionPrefix, b.SessionPrefix))
	})
	out.Sessions = out.Sessions[:min(len(out.Sessions), admissionSessionTop)]
	return out
}

func admissionAccountHash(account string) string {
	digest := sha256.Sum256([]byte(account))
	return "sha256:" + hex.EncodeToString(digest[:8])
}

func admissionKeyFor(provider accounts.Provider, accountID, model string) admissionKey {
	if model == "" {
		model = "default"
	}
	return admissionKey{provider: provider, account: accountID, model: model}
}

// admittedSessionCounts is, per account keyed by ScoreKey, the sessions with
// at least one admitted request in flight. A request waiting in the queue
// burns nothing, so it is not live.
func (a *admissionControl) admittedSessionCounts() map[string]int {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	counts := map[string]int{}
	for who, entry := range a.sessions {
		if entry.active > 0 {
			counts[selectacct.ScoreKey(providerForStoredSession(who.agent), entry.account)]++
		}
	}
	return counts
}

func (a *admissionControl) closedAccounts() map[string]bool {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var out map[string]bool
	for key, bucket := range a.buckets {
		if key.account == "" || !a.closedLocked(bucket) {
			continue
		}
		if out == nil {
			out = map[string]bool{}
		}
		out[selectacct.ScoreKey(schedulerAccountProvider(key.provider), key.account)] = true
	}
	return out
}
