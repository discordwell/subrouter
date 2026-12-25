package selectacct

import (
	"time"

	"github.com/discordwell/subrouter/account"
)

// A Codex week starts with the account's first request and then runs whether or
// not anybody spends, so an account whose week has not started holds a week that
// the pool gets no nearer to. The budget model sends it the next new session
// (budget.Loss), and the daemon that holds it sends it one small turn itself
// (PATCHES §90, ClaimStartMark). A start mark keeps the second from following the
// first while no reading shows the clock running yet.

// StartSentMarkDuration is how long a start mark stands. Long enough for a usage
// reading to see the clock running (one 2-minute window cache, one 30 s sweep, and
// the provider's own delay), short enough that a session that never reached the
// provider is followed by another try soon.
const StartSentMarkDuration = 10 * time.Minute

// NoteNewSession records that the router gave a new session to acct, one of this
// daemon's own, ranked with scheduler: if that ranking read acct's week as
// unstarted, the account carries a start mark (a later session extends it). It
// reports whether it set one.
func (r *SchedulerRef) NoteNewSession(scheduler Scheduler, acct account.Account) bool {
	if r == nil || acct.ID == "" || !scheduler.score(acct.Provider, acct.ID).WeeklyUnstarted {
		return false
	}
	now := time.Now()
	key := ScoreKey(acct.Provider, acct.ID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.startSentUntil == nil {
		r.startSentUntil = make(map[string]time.Time)
	}
	for k, until := range r.startSentUntil {
		if !until.After(now) {
			delete(r.startSentUntil, k)
		}
	}
	r.startSentUntil[key] = now.Add(StartSentMarkDuration)
	return true
}

// ClaimStartMark sets the start mark of a local account at at, for a request
// the daemon sends itself to start the account's week (PATCHES §90), unless a
// mark is live at at: a new session placed there first, or an earlier send,
// already started it, so there is one start per mark, whoever comes first.
// It reports the mark's expiry and whether it set it.
func (r *SchedulerRef) ClaimStartMark(provider account.Provider, accountID string, at time.Time) (time.Time, bool) {
	if r == nil || accountID == "" {
		return time.Time{}, false
	}
	key := ScoreKey(provider, accountID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.startSentUntil[key].After(at) {
		return time.Time{}, false
	}
	if r.startSentUntil == nil {
		r.startSentUntil = make(map[string]time.Time)
	}
	until := at.Add(StartSentMarkDuration)
	r.startSentUntil[key] = until
	return until, true
}

// StartSentUntil reports when the account's start mark expires, while it stands.
func (r *SchedulerRef) StartSentUntil(provider account.Provider, accountID string) (time.Time, bool) {
	if r == nil {
		return time.Time{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	until, ok := r.startSentUntil[ScoreKey(provider, accountID)]
	return until, ok && until.After(time.Now())
}
