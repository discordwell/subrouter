package proxy

import (
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// restoredUsageMaxAge bounds how old a saved observation may be and still
// seed routing. The previous worker rewrites the snapshot on every usage
// sweep, so a normal swap restores minutes-old windows; a long outage
// restores nothing and keeps the optimistic default.
const restoredUsageMaxAge = 2 * time.Hour

// SeedScoresFromRestoredUsage gives the scheduler the usage page that the last
// worker saved, and says of how many accounts. Until a new worker had read them
// itself, every account counted as full of room: on 2026-10-14 a session walked
// fourteen Claude accounts whose week was spent, one 429 each, 51 seconds after
// a start. What is seeded is not Fresh and does not mark the scheduler
// refreshed, so the first reading runs and replaces it.
func (s Server) SeedScoresFromRestoredUsage(now time.Time) int {
	if s.AccountRef == nil || s.SchedulerRef == nil {
		return 0
	}
	all, generation := s.AccountRef.Snapshot()
	scores := make([]selectacct.Score, 0, len(all))
	for _, account := range oauthAccounts(all) {
		windows, ok := s.AccountRef.restoredUsageWindows(account, now)
		if !ok {
			continue
		}
		score := scoreFromUsageWindows(account.Provider, account.ID, windows)
		score.Provider = account.Provider
		score.Fresh = false
		scores = append(scores, score)
	}
	if len(scores) == 0 {
		return 0
	}
	if _, published := s.SchedulerRef.MergeScoresForAccountGeneration(scores, generation); !published {
		if s.Logger != nil {
			s.Logger.Warn("saved usage scores were not seeded; the account generation moved",
				"accounts", len(scores), "generation", generation)
		}
		return 0
	}
	return len(scores)
}

// ReadSince reports that the usage of any account of a provider was read since
// then, by this worker or by the last one, whose saved page counts only while
// the accounts and their logins are the same.
func (r *AccountRef) ReadSince(provider accounts.Provider, then time.Time) bool {
	r.usageWindowsMu.Lock()
	defer r.usageWindowsMu.Unlock()
	for key, entry := range r.usageWindows {
		if strings.HasSuffix(key, "\x00"+string(provider)) && entry.at.After(then) {
			return true
		}
	}
	return false
}

// restoredUsageWindows returns the saved windows for account as of now: a
// window whose reset has passed reads as unused (its quota is back; keeping
// the window keeps the account in that window's model pool), and the rest
// count down from now rather than from when they were observed.
func (r *AccountRef) restoredUsageWindows(account accounts.Account, now time.Time) ([]accounts.UsageWindow, bool) {
	key := account.ID + "\x00" + string(account.Provider)
	r.usageWindowsMu.Lock()
	entry, ok := r.usageWindows[key]
	r.usageWindowsMu.Unlock()
	if !ok || len(entry.windows) == 0 || entry.at.IsZero() || now.Sub(entry.at) > restoredUsageMaxAge {
		return nil, false
	}
	if entry.credentialKey != "" && entry.credentialKey != usageWindowsCredentialKey(account) {
		return nil, false
	}
	windows := make([]accounts.UsageWindow, 0, len(entry.windows))
	for _, window := range entry.windows {
		resetAt := window.ResetAt
		if resetAt.IsZero() && window.ResetAfterSeconds > 0 {
			resetAt = entry.at.Add(time.Duration(window.ResetAfterSeconds) * time.Second)
		}
		if !resetAt.IsZero() {
			if !resetAt.After(now) {
				window.UsedPercent = 0
				window.ResetAt = time.Time{}
				window.ResetAfterSeconds = 0
				windows = append(windows, window)
				continue
			}
			window.ResetAt = resetAt
			window.ResetAfterSeconds = int64(resetAt.Sub(now) / time.Second)
		}
		windows = append(windows, window)
	}
	return windows, len(windows) > 0
}
