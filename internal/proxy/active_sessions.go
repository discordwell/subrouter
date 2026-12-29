package proxy

import (
	"maps"
	"sync"
	"time"

	"github.com/discordwell/subrouter/session"
)

type ActiveSessions struct {
	mu     sync.Mutex
	counts map[string]int
	// awaited is the sessions that were given their place here and whose first turn has not
	// come (Await): each is in counts once for that.
	awaited map[string]*time.Timer
	// lastSeen is the wall clock of each session's most recent turn. It is
	// deliberately in-memory: session.Assignment already carries UpdatedAt, but
	// that field is only written by Sessions.Put, and refreshing it per request
	// would add a second flock plus a full sessions.json re-read to every
	// proxied request -- the same cost that already makes WithLiveSessionCounts
	// degrade as that never-pruned store grows.
	lastSeen map[string]time.Time
	// startedAt bounds what an unseen session can be: see sessionIdle.
	startedAt time.Time
	// forcedRerank marks sessions whose NEXT turn is a forced switch the
	// current connection could not act on (markForcedRerank).
	forcedRerank map[string]time.Time
	// nextLook is when a chat that is past the plans looks for a cheaper place again (looks).
	nextLook map[string]time.Time
	// placing makes a choice one step: the live counts it reads and the
	// placement it records (turnPlacement.choose, PATCHES §117).
	placing sync.Mutex
	// placed is every turn's placement in flight, and turns every turn, wherever it
	// is served: counts has only those on this daemon's accounts. Under mu.
	placed, turns map[*turnPlacement]bool
}

// forcedRerankTTL bounds how long a forced re-rank waits for the session's
// next turn. It is the reconnect Codex makes on a 1013, seconds away; a
// session that never comes back must not carry the mark into a later turn
// that has nothing to do with it.
const forcedRerankTTL = 5 * time.Minute

// markForcedRerank records that the session was FORCED off its account where
// the one ranking could not run: mid-socket, the Codex websocket quota
// failover can only close the connection (1013) so the client reconnects. The
// reconnect is a new request, and takeForcedRerank makes it rank across every
// pool as a forced switch (P8) rather than ride the alternate's fresh pin as a
// warm session.
func (a *ActiveSessions) markForcedRerank(agentType, sessionID string) {
	if a == nil || sessionID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.forcedRerank == nil {
		a.forcedRerank = map[string]time.Time{}
	}
	now := time.Now()
	for key, at := range a.forcedRerank {
		if now.Sub(at) > forcedRerankTTL {
			delete(a.forcedRerank, key)
		}
	}
	a.forcedRerank[session.ScopedSessionKey(agentType, sessionID)] = now
}

// forcedRerankDue is whether a live markForcedRerank waits for the session's next turn.
func (a *ActiveSessions) forcedRerankDue(agentType, sessionID string) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Since(a.forcedRerank[session.ScopedSessionKey(agentType, sessionID)]) <= forcedRerankTTL
}

// takeForcedRerank reports and clears a live markForcedRerank.
func (a *ActiveSessions) takeForcedRerank(agentType, sessionID string) bool {
	if !a.forcedRerankDue(agentType, sessionID) {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.forcedRerank, session.ScopedSessionKey(agentType, sessionID))
	return true
}

// looks is whether it is time for the chat to look for a cheaper place, and then the next time is after so long.
func (a *ActiveSessions) looks(agentType, sessionID string, every time.Duration) bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	next := a.nextLook[session.ScopedSessionKey(agentType, sessionID)]
	a.mu.Unlock()
	if time.Now().Before(next) {
		return false
	}
	a.looksIn(agentType, sessionID, every)
	return true
}

// looksIn has the chat look for a cheaper place no sooner than after so long.
func (a *ActiveSessions) looksIn(agentType, sessionID string, long time.Duration) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(a.nextLook, func(_ string, at time.Time) bool { return now.After(at) })
	if a.nextLook == nil {
		a.nextLook = map[string]time.Time{}
	}
	a.nextLook[session.ScopedSessionKey(agentType, sessionID)] = now.Add(long)
}

func NewActiveSessions() *ActiveSessions {
	return &ActiveSessions{counts: map[string]int{}, lastSeen: map[string]time.Time{}, startedAt: time.Now()}
}

// Uptime is how long this tracker has been observing turns. A session it has
// never seen had no turn in that time, which is the only thing a restarted
// daemon can say about it.
func (a *ActiveSessions) Uptime() (time.Duration, bool) {
	if a == nil || a.startedAt.IsZero() {
		return 0, false
	}
	return time.Since(a.startedAt), true
}

func (a *ActiveSessions) Begin(agentType, sessionID string) func() {
	if a == nil || sessionID == "" {
		return func() {}
	}
	key := session.ScopedSessionKey(agentType, sessionID)
	a.mu.Lock()
	a.addLocked(key, 1)
	if first := a.awaited[key]; first != nil {
		first.Stop()
		a.endAwaitLocked(key)
	}
	a.sweepLastSeenLocked()
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		// Stamp on release too: a long streaming turn should count as idle from
		// when it finished, not from when it started.
		a.addLocked(key, -1)
	}
}

func (a *ActiveSessions) addLocked(key string, n int) {
	if a.lastSeen == nil {
		a.lastSeen = map[string]time.Time{}
	}
	a.lastSeen[key] = time.Now()
	if a.counts[key] += n; a.counts[key] <= 0 {
		delete(a.counts, key)
	}
}

// Await counts a session that was given its place here as live until its first turn begins,
// or for so long.
func (a *ActiveSessions) Await(agentType, sessionID string, limit time.Duration) {
	if a == nil || sessionID == "" {
		return
	}
	key := session.ScopedSessionKey(agentType, sessionID)
	a.mu.Lock()
	defer a.mu.Unlock()
	if was := a.awaited[key]; was != nil {
		was.Stop()
		a.endAwaitLocked(key)
	}
	a.addLocked(key, 1)
	if a.awaited == nil {
		a.awaited = map[string]*time.Timer{}
	}
	var timer *time.Timer
	timer = time.AfterFunc(limit, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.awaited[key] == timer {
			a.endAwaitLocked(key)
		}
	})
	a.awaited[key] = timer
}

func (a *ActiveSessions) endAwaitLocked(key string) {
	delete(a.awaited, key)
	a.addLocked(key, -1)
}

const (
	// lastSeenSweepThreshold bounds the lastSeen map. Unlike counts, which is
	// deleted on release, lastSeen must outlive the request -- so without a
	// sweep it would grow for the life of the daemon, one entry per session
	// ever routed.
	lastSeenSweepThreshold = 1024
	// lastSeenRetention is far longer than any migration decision window, so
	// sweeping can never turn a known-idle session back into an unknown (and
	// therefore warm, un-migratable) one while the decision still matters.
	lastSeenRetention = 24 * time.Hour
)

func (a *ActiveSessions) sweepLastSeenLocked() {
	if len(a.lastSeen) <= lastSeenSweepThreshold {
		return
	}
	cutoff := time.Now().Add(-lastSeenRetention)
	for key, seen := range a.lastSeen {
		if seen.Before(cutoff) && a.counts[key] == 0 {
			delete(a.lastSeen, key)
		}
	}
}

// IdleSince reports how long a session has gone without a turn. The false
// return means "no turn observed by this process" -- which callers must treat
// as warm, not cold: the daemon may simply have restarted while the upstream
// cache stayed live, and mistaking that for idleness would throw away a warm
// prefix. It self-corrects on the session's next request.
func (a *ActiveSessions) IdleSince(agentType, sessionID string) (time.Duration, bool) {
	if a == nil || sessionID == "" {
		return 0, false
	}
	key := session.ScopedSessionKey(agentType, sessionID)
	a.mu.Lock()
	defer a.mu.Unlock()
	seen, ok := a.lastSeen[key]
	if !ok {
		return 0, false
	}
	return time.Since(seen), true
}

func (a *ActiveSessions) Active(agentType, sessionID string) bool {
	if a == nil || sessionID == "" {
		return false
	}
	key := session.ScopedSessionKey(agentType, sessionID)
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.counts[key] > 0
}

// ActiveKeys snapshots the scoped session keys with in-flight work.
func (a *ActiveSessions) ActiveKeys() map[string]bool {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	keys := make(map[string]bool, len(a.counts))
	for key, count := range a.counts {
		if count > 0 {
			keys[key] = true
		}
	}
	return keys
}

// activeSessionCountsByAccount counts sessions with in-flight work per
// account, by which the budget model knows how many more an account takes. The
// session store's CountByAccount is NOT usable for this: sticky assignments are
// never pruned, so its counts grow monotonically (a day-old store already exceeds
// what any active account takes). Falls back to the all-time counts when no
// ActiveSessions tracker is wired.
func (s Server) activeSessionCountsByAccount() map[string]int {
	if s.Sessions == nil {
		return nil
	}
	if s.ActiveSessions == nil {
		return s.Sessions.CountByAccount()
	}
	counts := map[string]int{}
	for holder, n := range s.Sessions.CountsOf(maps.Keys(s.ActiveSessions.ActiveKeys())) {
		counts[holder.AccountID] += n
	}
	return counts
}
