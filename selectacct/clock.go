package selectacct

import (
	"time"

	"github.com/discordwell/subrouter/internal/budget"
)

// Ranking on a clock of the caller's: internal/poolsim plays days that have
// not happened through this package. The daemon never calls anything here.

// WithClock returns a scheduler that reads the time from now.
func (s Scheduler) WithClock(now func() time.Time) Scheduler {
	s.now = now
	return s
}

func (s Scheduler) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// BurnMeter measures what the sessions on each Claude account spend as
// SchedulerRef does, for a caller that builds its own schedulers.
type BurnMeter struct{ tracker burnTracker }

// NewBurnMeter returns a meter that reads the time from now.
func NewBurnMeter(now func() time.Time) *BurnMeter {
	return &BurnMeter{tracker: burnTracker{now: now}}
}

// Observe records the readings behind scheduler's scores and the live session
// count of each account, keyed by ScoreKey.
func (m *BurnMeter) Observe(scheduler Scheduler, live map[string]int, at time.Time) {
	m.tracker.observeLive(live, at)
	m.tracker.observeScores(scheduler)
}

// Burned is SchedulerRef.Burned for the readings observed so far.
func (m *BurnMeter) Burned() map[string]budget.Burned { return m.tracker.spending() }

// RestoreBurned is SchedulerRef.RestoreBurned.
func (m *BurnMeter) RestoreBurned(burned map[string]budget.Burned, at time.Time) {
	m.tracker.restore(burned, at)
}
