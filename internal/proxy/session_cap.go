package proxy

import (
	"cmp"
	"slices"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/config"
	"github.com/discordwell/subrouter/selectacct"
)

// The found cap (PATCHES §156.1): how many sessions a Claude account of this
// daemon takes before the provider answers "too many requests". It is found by
// trying, and forgotten at a restart. The owner, 2026-12-21: "I'm just going to
// try ramping it, and then if we keep getting rate limit errors, we actually
// need to start decreasing the cap. It should not be like, 'Oh we'll refuse it
// if it's more than 4.' It should be, 'If it's more than the cap that we
// found.'"
//
// The numbers are chosen and not measured. No session had such an answer in the
// 60 hours to 2026-12-22T05:33Z, with up to 48 active on an account in a minute.
const (
	// capRefusals refusals within capWindow lower the cap.
	capRefusals = 3
	capWindow   = 5 * time.Minute
	// capBurst is how close together refusals count as one, as the admission
	// gate has it (admissionTuneHold).
	capBurst = 10 * time.Second
	// capQuiet is how long after the last refusal the cap rises by capStep, and
	// capEvery how often after that. From the lowest it is at 16 after 15
	// minutes and at the most after 75.
	capQuiet = 10 * time.Minute
	capEvery = 5 * time.Minute
	capStep  = 4
)

// sessionCap is what one account was found to take.
type sessionCap struct {
	// cap stood at since, the last refusal.
	cap   int
	since time.Time
	// refusals are those that count toward the next fall.
	refusals []sessionRefusal
	// logged is the cap last logged.
	logged int
}

type sessionRefusal struct {
	session string
	at      time.Time
}

// at is the cap at now.
func (c *sessionCap) at(now time.Time) int {
	quiet := now.Sub(c.since) - capQuiet
	if quiet < 0 {
		return min(config.InForce().MostChats(), c.cap)
	}
	return min(config.InForce().MostChats(), c.cap+capStep*(1+int(quiet/capEvery)))
}

// refused notes a refusal of one of the account's running sessions, and reports
// whether it lowers the cap: to a quarter under the sessions that ran, as the
// admission gate lowers its own limit. While more run than the cap allows it
// keeps new ones out already, and has to come true before it can prove too high.
func (c *sessionCap) refused(session string, running int, now time.Time) bool {
	c.cap, c.since = c.at(now), now
	if running > c.cap {
		return false
	}
	c.refusals = slices.DeleteFunc(c.refusals, func(r sessionRefusal) bool { return now.Sub(r.at) > capWindow })
	for _, r := range c.refusals {
		if r.session == session || now.Sub(r.at) < capBurst {
			return false
		}
	}
	if c.refusals = append(c.refusals, sessionRefusal{session, now}); len(c.refusals) < capRefusals {
		return false
	}
	c.refusals = nil
	lower := max(1, config.InForce().ChatsPerAccount/2, 3*running/4) // never under half the usual number
	if lower >= c.cap {
		return false
	}
	c.cap = lower
	return true
}

// sessionCaps holds the Claude accounts refused lately, by ID.
type sessionCaps struct {
	mu    sync.Mutex
	found map[string]*sessionCap
}

// capChange is a cap that moved, for the log.
type capChange struct {
	account  string
	from, to int
}

func (s *sessionCaps) refused(account, session string, running int, now time.Time) (change capChange, lowered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.found[account]
	if c == nil {
		if s.found == nil {
			s.found = map[string]*sessionCap{}
		}
		c = &sessionCap{cap: config.InForce().MostChats(), logged: config.InForce().MostChats()}
		s.found[account] = c
	}
	before := c.at(now)
	if lowered = c.refused(session, running, now); lowered {
		c.logged = c.cap
	}
	return capChange{account, before, c.cap}, lowered
}

// at is each cap below the most, by account.
func (s *sessionCaps) at(now time.Time) map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for account, c := range s.found {
		if most := c.at(now); most < config.InForce().MostChats() {
			out[account] = most
		}
	}
	return out
}

// risen is every cap that rose since it was last logged. One back at the most
// is forgotten.
func (s *sessionCaps) risen(now time.Time) []capChange {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []capChange
	for account, c := range s.found {
		most := c.at(now)
		if most > c.logged {
			out = append(out, capChange{account, c.logged, most})
			c.logged = most
		}
		if most == config.InForce().MostChats() && now.Sub(c.since) > capWindow {
			delete(s.found, account)
		}
	}
	return out
}

// noteRefusal counts a throttled answer to who toward its account's found cap, which only a Claude account has.
func (a *admissionControl) noteRefusal(key admissionKey, who admissionSessionKey, now time.Time) {
	if key.provider != accounts.ProviderClaude {
		return
	}
	running := a.runningOn(key.account)
	if change, lowered := a.caps.refused(key.account, who.session, running, now); lowered {
		a.log().Info("session cap lowered", "account", key.account, "sessions", running, "from", change.from, "to", change.to)
	}
}

func (a *admissionControl) runningOn(claudeAccount string) int {
	return a.admittedSessionCounts()[selectacct.ScoreKey(accounts.ProviderClaude, claudeAccount)]
}

// mostSessions is the most sessions that each Claude account takes now, by ID, however
// much its budget has room for: what the provider was found to serve, and the usual number
// or, where the gate lets more turns run at once, that many. One more has it go on
// climbing (admission_tune.go). This is known before the first of a burst has come to the gate.
func (a *admissionControl) mostSessions(now time.Time) func(account string) int {
	if a == nil {
		return func(string) int { return 0 }
	}
	found := a.caps.at(now)
	a.mu.Lock()
	defer a.mu.Unlock()
	limits, atOnce := a.limits, map[string]int{}
	for key, bucket := range a.buckets {
		if key.provider == accounts.ProviderClaude {
			atOnce[key.account] = max(atOnce[key.account], bucket.limit)
		}
	}
	return func(account string) int {
		most := max(config.InForce().ChatsPerAccount, 1+cmp.Or(atOnce[account], limits.limitFor(admissionKey{account: account})))
		return min(most, cmp.Or(found[account], most))
	}
}

// logRisenCaps logs each step a found cap took back up.
func (a *admissionControl) logRisenCaps(now time.Time) {
	if a == nil {
		return
	}
	for _, change := range a.caps.risen(now) {
		a.log().Info("session cap raised", "account", change.account, "sessions", a.runningOn(change.account), "from", change.from, "to", change.to)
	}
}
