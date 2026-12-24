package proxy

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/config"
)

// admissionLimits sizes the admission gate. One value is swapped whole under
// admissionControl.mu, so every path sees one consistent set.
type admissionLimits struct {
	// Limit is how many requests one (provider, account, model) bucket runs
	// at once.
	Limit int `json:"limit"`
	// Queue is how many more may wait in a bucket before new ones are
	// refused (admission_queue_full).
	Queue int `json:"queue"`
	// SpillQueue is how many may wait before a new request spills to an
	// account with a free slot; 0 never spills. A short queue keeps a
	// session's prompt cache; a long one only adds latency.
	SpillQueue int `json:"spill_queue"`
	// ClosedQueue is how many waiting requests close a bucket (closed), for
	// placement to refuse its account new sessions; 0 never closes one.
	ClosedQueue int `json:"closed_queue"`
	// PerAccount overrides Limit for every bucket of an account, keyed by
	// account id.
	PerAccount map[string]int `json:"per_account,omitempty"`
	// Tune moves each Claude bucket's limit from its configured value
	// (admission_tune.go).
	Tune admissionTune `json:"tune"`
}

// The limits with no config.json.
const (
	defaultAdmissionLimit      = 6
	defaultAdmissionQueue      = 64
	defaultAdmissionSpillQueue = 8
)

func defaultAdmissionLimits() admissionLimits {
	return admissionLimits{
		Limit:       defaultAdmissionLimit,
		Queue:       defaultAdmissionQueue,
		SpillQueue:  defaultAdmissionSpillQueue,
		ClosedQueue: defaultAdmissionQueue / 4,
		Tune:        admissionTune{On: true, Min: 4, Max: budget.MostSessions},
	}
}

// limitFor is the configured limit of key's bucket.
func (l admissionLimits) limitFor(key admissionKey) int {
	if limit, ok := l.PerAccount[key.account]; ok {
		return limit
	}
	return l.Limit
}

func (l admissionLimits) String() string {
	raw, _ := json.Marshal(l)
	return string(raw)
}

// configLimits is the limits with the turns of config.json.
func configLimits(stateDir string) (admissionLimits, error) {
	settings, _, _, err := config.Now(stateDir)
	limits := defaultAdmissionLimits()
	limits.Limit = settings.Turns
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

// setLimits puts next in force and returns the limits it replaced. A bucket
// whose configured limit changed starts again from it; one still tuning keeps
// its tuned limit inside the new bounds. A raise
// grants queued requests in FIFO order at once; a lower limit only stops new
// grants until the bucket's active count falls under it. Nothing already
// queued is dropped or reordered, even past a lowered queue.
func (a *admissionControl) setLimits(next admissionLimits) admissionLimits {
	a.mu.Lock()
	defer a.mu.Unlock()
	previous := a.limits
	a.limits = next
	now := time.Now()
	for key, bucket := range a.buckets {
		if limit := next.retuned(previous, key, bucket.limit); limit != bucket.limit {
			bucket.limit = limit
			// Waiters behind a recovery ramp that had reached the old limit
			// armed no timer; wake them to arm one for the new limit.
			close(bucket.changed)
			bucket.changed = make(chan struct{})
		}
		a.wakeLocked(key, bucket, now)
	}
	return previous
}

func (a *admissionControl) closedLocked(bucket *admissionBucket) bool {
	return bucket != nil && a.limits.ClosedQueue > 0 && len(bucket.waiters) >= a.limits.ClosedQueue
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
	if err != nil || next.String() == f.inForce {
		return
	}
	f.inForce = next.String()
	if previous := f.control.setLimits(next); previous.String() != f.inForce {
		f.logger.Info("the turns at once changed", "old", previous.String(), "new", f.inForce)
	}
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
// restart, tunes the Claude buckets and logs the gate's minute lines.
func (r *AccountRef) StartAdmission(ctx context.Context, stateDir string, logger *slog.Logger) {
	if r == nil {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	control := r.sharedAdmission()
	control.setLogger(logger)
	control.setLimits(defaultAdmissionLimits())
	turns := &turnsFile{stateDir: stateDir, control: control, logger: logger}
	turns.poll()
	go turns.watch(ctx)
	go runAdmission(ctx, control, logger)
}
