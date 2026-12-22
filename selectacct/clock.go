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

// PaceMeter measures each local Claude account's weekly burn as SchedulerRef
// does, for a caller that builds its own schedulers.
type PaceMeter struct{ tracker paceTracker }

// NewPaceMeter returns a meter that reads the time from now.
func NewPaceMeter(now func() time.Time) *PaceMeter {
	return &PaceMeter{tracker: paceTracker{now: now}}
}

// Observe records the readings behind scheduler's scores and the live session
// count of each account, keyed by ScoreKey, and returns scheduler with the
// burn measured so far.
func (m *PaceMeter) Observe(scheduler Scheduler, live map[string]int, at time.Time) Scheduler {
	m.tracker.observeLive(live, at)
	m.tracker.observeScores(scheduler)
	return scheduler.withPaces(*m.tracker.snapshot.Load())
}

// Burned is SchedulerRef.Burned for the readings observed so far.
func (m *PaceMeter) Burned() map[string]budget.Burned { return m.tracker.spending() }

// RestoreBurned is SchedulerRef.RestoreBurned.
func (m *PaceMeter) RestoreBurned(burned map[string]budget.Burned, at time.Time) {
	m.tracker.restore(burned, at)
}
