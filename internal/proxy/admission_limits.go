package proxy

import (
	"context"
	"fmt"
	"log/slog"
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

// configLimits is the limits with the turns of config.json.
func configLimits(stateDir string) (admissionLimits, error) {
	settings, _, _, err := config.Now(stateDir)
	limits := defaultAdmissionLimits()
	limits.Limit = settings.TurnsPerAccount
	for name, account := range settings.Accounts {
		if account.Turns > 0 {
			if limits.PerAccount == nil {
				limits.PerAccount = map[string]int{}
			}
			limits.PerAccount[name] = account.Turns
		}
	}
	return limits, err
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

// turnsPoll is how often the turns of config.json are read again.
const turnsPoll = 2 * time.Second

// turnsFile keeps a gate's limits in step with config.json. What was in force stays while the file cannot be read (config.Now).
type turnsFile struct {
	stateDir string
	control  *admissionControl
	logger   *slog.Logger
	inForce  string
}

func (f *turnsFile) poll() {
	next, err := configLimits(f.stateDir)
	said := fmt.Sprint(next.Limit, " ", next.PerAccount)
	if err != nil || said == f.inForce {
		return
	}
	if f.control.setLimits(next); f.inForce != "" {
		f.logger.Info("the turns at once changed", "old", f.inForce, "new", said)
	}
	f.inForce = said
}

func (f *turnsFile) watch(ctx context.Context) {
	ticker := time.NewTicker(turnsPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			f.poll()
		}
	}
}

// StartAdmission puts the turns of config.json in force, then, while ctx lives, re-reads them, so a change takes effect with no
// restart.
func (r *AccountRef) StartAdmission(ctx context.Context, stateDir string, logger *slog.Logger) {
	if r == nil {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	control := r.sharedAdmission()
	control.setLogger(logger)
	turns := &turnsFile{stateDir: stateDir, control: control, logger: logger}
	turns.poll()
	go turns.watch(ctx)
}
