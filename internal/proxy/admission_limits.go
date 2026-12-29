package proxy

import (
	"time"

	"github.com/discordwell/subrouter/internal/config"
)

// admissionLimits sizes the admission gate. One value is swapped whole under
// admissionControl.mu, so every path sees one consistent set.
type admissionLimits struct {
	// Limit is how many requests one (provider, account, model) bucket runs
	// at once at most (turns_per_account).
	Limit int
	// PerAccount overrides Limit for every bucket of an account, keyed by
	// account id.
	PerAccount map[string]int
	// Queue is how many more may wait in a bucket before new ones are
	// refused (admission_queue_full).
	Queue int
	// SpillQueue is how many may wait before a request of a chat that is not
	// cached here spills to an account with a free slot.
	SpillQueue int
	// ClosedQueue is how many waiting requests close a bucket (closed), for
	// placement to refuse its account new sessions.
	ClosedQueue int
}

const (
	defaultAdmissionQueue      = 64
	defaultAdmissionSpillQueue = 8
)

func defaultAdmissionLimits() admissionLimits {
	return admissionLimits{
		Limit:       config.InForce().TurnsPerAccount,
		Queue:       defaultAdmissionQueue,
		SpillQueue:  defaultAdmissionSpillQueue,
		ClosedQueue: defaultAdmissionQueue / 4,
	}
}

// limitFor is the configured limit of key's bucket.
func (l admissionLimits) limitFor(key admissionKey) int {
	if limit, ok := l.PerAccount[key.account]; ok {
		return limit
	}
	return l.Limit
}

// setLimits puts next in force. A bucket whose limit changed starts again from it. A raise
// grants queued requests in FIFO order at once; a lower limit only stops new
// grants until the bucket's active count falls under it. Nothing already
// queued is dropped or reordered, even past a lowered queue.
func (a *admissionControl) setLimits(next admissionLimits) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.limits = next
	now := time.Now()
	for key, bucket := range a.buckets {
		if limit := next.limitFor(key); limit != bucket.limit {
			bucket.limit, bucket.found = limit, 0
			// Waiters behind a recovery ramp that had reached the old limit
			// armed no timer; wake them to arm one for the new limit.
			close(bucket.changed)
			bucket.changed = make(chan struct{})
		}
		a.wakeLocked(key, bucket, now)
	}
}

func (a *admissionControl) closedLocked(bucket *admissionBucket) bool {
	return bucket != nil && a.limits.ClosedQueue > 0 && len(bucket.waiters) >= a.limits.ClosedQueue
}

// SetTurns puts the turns of config.json in force, for all accounts and those of single ones by their ID.
func (r *AccountRef) SetTurns(most int, ofAccount map[string]int) {
	if r == nil {
		return
	}
	limits := defaultAdmissionLimits()
	limits.Limit, limits.PerAccount = most, ofAccount
	r.sharedAdmission().setLimits(limits)
}
