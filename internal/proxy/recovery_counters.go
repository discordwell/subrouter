package proxy

import (
	"sync"
	"time"
)

// RecoveryCounters is the last hour of Codex's capacity recovery: requests that
// waited on their account, that an egress or Azure took over, and that failed.
type RecoveryCounters struct {
	RetriesHeld          int64 `json:"retries_held"`
	Retryable503Handoffs int64 `json:"retryable_503_handoffs"`
	Exhausted            int64 `json:"exhausted"`
}

// recoveryCounterStore counts by minute.
type recoveryCounterStore struct {
	mu      sync.Mutex
	minutes map[int64]RecoveryCounters
}

func (s *recoveryCounterStore) add(kind string, now time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	minute := s.prune(now)
	c := s.minutes[minute]
	switch kind {
	case "held":
		c.RetriesHeld++
	case "handoff_503":
		c.Retryable503Handoffs++
	case "exhausted":
		c.Exhausted++
	}
	if s.minutes == nil {
		s.minutes = map[int64]RecoveryCounters{}
	}
	s.minutes[minute] = c
}

func (s *recoveryCounterStore) snapshot(now time.Time) (sum RecoveryCounters) {
	if s == nil {
		return sum
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(now)
	for _, c := range s.minutes {
		sum.RetriesHeld += c.RetriesHeld
		sum.Retryable503Handoffs += c.Retryable503Handoffs
		sum.Exhausted += c.Exhausted
	}
	return sum
}

func (s *recoveryCounterStore) prune(now time.Time) (minute int64) {
	minute = now.Unix() / 60
	for old := range s.minutes {
		if old < minute-59 {
			delete(s.minutes, old)
		}
	}
	return minute
}
