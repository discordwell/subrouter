package proxy

import (
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/selectacct"
)

// What a running session was measured to spend outlives a restart (PATCHES
// §156.2).

// poolBurnKept is how long the pool's last measured burn is gone by when no new
// one comes, as after a night without work.
const poolBurnKept = 24 * time.Hour

// agentsKept is for how long the count of the daemon before this one says how many
// agents run: over an update or a restart, and not over a night.
const agentsKept = 10 * time.Minute

// sessionBurnFile is the measured burn on disk.
type sessionBurnFile struct {
	// At is when it was saved, and Accounts what each account's sessions had
	// spent in the two hours before that (SchedulerRef.Burned).
	At       time.Time                `json:"at"`
	Accounts map[string]budget.Burned `json:"burned"`
	// Pool is what a session spent an hour on all of them, in weeks of the
	// standard plan, as last measured on enough of them at PoolAt.
	Pool   float64   `json:"pool_burn"`
	PoolAt time.Time `json:"pool_burn_at"`
	// Agents is how many agents ran on this machine on average, over Counts counts
	// (SchedulerRef.AgentCounts). A build from before 2026-12-25 leaves them out.
	Agents map[accounts.Provider]float64 `json:"agents,omitempty"`
	Counts int                           `json:"agent_counts,omitempty"`
	// Ages is how long chats and subagents last (SchedulerRef.Ages). A build from before 2026-12-29 leaves it out.
	Ages [2]budget.Burned `json:"ages,omitzero"`
}

// RestoreSessionBurn starts from the burn a daemon before this one measured. A
// file that is missing or damaged is a first start.
func (s Server) RestoreSessionBurn(now time.Time) {
	raw, err := os.ReadFile(s.SessionBurnFile)
	if s.SchedulerRef == nil || err != nil {
		return
	}
	var saved sessionBurnFile
	if err := json.Unmarshal(raw, &saved); err != nil || saved.At.After(now) {
		return
	}
	s.SchedulerRef.RestoreBurned(saved.Accounts, saved.At)
	s.SchedulerRef.NotePoolBurn(saved.Pool, saved.PoolAt)
	s.SchedulerRef.RestoreAges(saved.Ages)
	if now.Sub(saved.At) < agentsKept {
		s.SchedulerRef.RestoreAgents(saved.Agents, saved.Counts)
	}
	if s.Logger != nil {
		s.Logger.Info("restored what sessions were measured to spend", "accounts", len(saved.Accounts), "pool", roundPace(saved.Pool), "saved", saved.At)
	}
}

// keepSessionBurn notes the pool's burn when enough of it was measured on rows,
// this daemon's own, and saves it with each account's.
func (s Server) keepSessionBurn(rows []AccountUsageStatus, now time.Time) error {
	burned := s.SchedulerRef.Burned()
	if pool := poolBurned(rows, burned); pool.Enough() {
		s.SchedulerRef.NotePoolBurn(pool.Spent/pool.Hours, now)
	}
	burn, at := s.SchedulerRef.PoolBurn()
	agents, counts := s.SchedulerRef.AgentCounts()
	if s.SessionBurnFile == "" || len(burned) == 0 && at.IsZero() && counts == 0 {
		return nil
	}
	return writeFileAtomic(s.SessionBurnFile, sessionBurnFile{At: now, Accounts: burned, Pool: burn, PoolAt: at, Agents: agents, Counts: counts, Ages: s.SchedulerRef.Ages()})
}

// poolBurned is what all the Claude accounts of rows spent, in weeks of the
// standard plan.
func poolBurned(rows []AccountUsageStatus, burned map[string]budget.Burned) budget.Burned {
	var pool budget.Burned
	for _, row := range rows {
		if row.Provider == accounts.ProviderClaude {
			b := accountBurned(row, burned)
			pool.Spent, pool.Hours = pool.Spent+b.Spent, pool.Hours+b.Hours
		}
	}
	return pool
}

func accountBurned(row AccountUsageStatus, burned map[string]budget.Burned) budget.Burned {
	b := burned[selectacct.ScoreKey(accounts.ProviderClaude, row.ID)]
	b.Spent *= planSize(row.Provider, row.PlanType)
	return b
}

// sessionBurnOf is what a running session spends an hour on each Claude account
// of rows: as measured there over the last two hours, as far as that is little
// on all of them, and as far as that is little too what was measured last.
func (s Server) sessionBurnOf(rows []AccountUsageStatus, now time.Time) func(AccountUsageStatus) float64 {
	burned := s.SchedulerRef.Burned()
	assumed, at := s.SchedulerRef.PoolBurn()
	if assumed <= 0 || now.Sub(at) > poolBurnKept {
		assumed = budget.ClaudeBurn
	}
	assumed = poolBurned(rows, burned).PerSession(assumed)
	return func(row AccountUsageStatus) float64 { return accountBurned(row, burned).PerSession(assumed) }
}

// longestAge is the most that one session counts for in how long running ones go on: a
// chat that has been open for a week says no more than that of an account's last day.
const longestAge = 12 * time.Hour

// runningOn is how many chats and subagents run on each Claude account, by its ID, and
// how many of each kind there are and how old they are together. A program's single
// question is a chat here.
func (s Server) runningOn(now time.Time) (on map[string][2]float64, running [2]float64, ages [2]time.Duration) {
	on = map[string][2]float64{}
	for key := range s.ActiveSessions.ActiveKeys() {
		agent, id, _ := strings.Cut(key, ":")
		held, ok := s.Sessions.Get(agent, id)
		if !ok || agent != "claude" {
			continue
		}
		n, kind := on[held.AccountID], 0
		if strings.Contains(id, subagentSessionInfix) {
			kind = 1
		}
		n[kind], running[kind], ages[kind] = n[kind]+1, running[kind]+1, ages[kind]+min(now.Sub(held.CreatedAt), longestAge)
		on[held.AccountID] = n
	}
	return on, running, ages
}
