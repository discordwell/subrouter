package selectacct

import (
	"maps"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// What the sessions of this daemon's Claude accounts spend, measured, and how many
// run. The budget model counts by it (internal/budget).

const (
	burnWindow = 2 * time.Hour
	// claimFall is a fall in the used share that only a claimed reset
	// explains. It keeps the roll, so the series starts again here.
	claimFall = 0.05
)

type burnTracker struct {
	mu     sync.Mutex
	series map[string]*burnSeries
	now    func() time.Time
	burned atomic.Pointer[map[string]budget.Burned]
	// restored is what each account's sessions had spent in the burnWindow up
	// to restoredAt, before a restart.
	restored   map[string]budget.Burned
	restoredAt time.Time
	// poolBurn is what a session last spent on the pool, at poolBurnAt.
	poolBurn   float64
	poolBurnAt time.Time
	// ages is the hours chats and subagents ran, each counted by how old they were (NoteAges).
	ages [2]budget.Burned
	// agents is the average of the last notes counts of NoteAgents.
	agents map[account.Provider]float64
	notes  int
}

type burnSeries struct {
	epoch time.Time
	// began is when its sessions were first counted.
	began     time.Time
	points    []burnPoint
	liveHours float64
	lastAt    time.Time
	lastCount int
}

type burnPoint struct {
	at        time.Time
	used      float64
	liveHours float64
}

func (p *burnTracker) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *burnTracker) seriesLocked(key string) *burnSeries {
	if p.series == nil {
		p.series = make(map[string]*burnSeries)
	}
	series := p.series[key]
	if series == nil {
		series = &burnSeries{}
		p.series[key] = series
	}
	return series
}

func (s *burnSeries) liveHoursAt(at time.Time) float64 {
	if s.lastAt.IsZero() {
		return s.liveHours
	}
	return s.liveHours + float64(s.lastCount)*at.Sub(s.lastAt).Hours()
}

func (p *burnTracker) observeScores(scheduler Scheduler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, score := range scheduler.scores {
		if score.Provider != account.ProviderClaude || !score.Fresh || score.MeasuredAt.IsZero() ||
			score.WeeklyRemaining <= 0 || score.WeeklyResetAt.IsZero() || !score.WeeklyResetAt.After(score.MeasuredAt) {
			continue
		}
		series := p.seriesLocked(key)
		if delta := score.WeeklyResetAt.Sub(series.epoch); delta > time.Minute || delta < -time.Minute {
			series.epoch, series.points = score.WeeklyResetAt, nil
		}
		used := 1 - score.WeeklyRemaining
		if n := len(series.points); n > 0 {
			last := series.points[n-1]
			if !score.MeasuredAt.After(last.at) {
				continue
			}
			if last.used-used > claimFall {
				series.points = nil
			} else {
				// The header and endpoint readings lag each other.
				used = math.Max(used, last.used)
			}
		}
		series.points = append(series.points, burnPoint{at: score.MeasuredAt, used: used, liveHours: series.liveHoursAt(score.MeasuredAt)})
	}
	p.publishLocked()
}

// ObserveLiveSessions records the live session count of each account, keyed
// by ScoreKey, at at. An account absent from counts has none.
func (r *SchedulerRef) ObserveLiveSessions(counts map[string]int, at time.Time) {
	r.burn.observeLive(counts, at)
}

func (p *burnTracker) observeLive(counts map[string]int, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key := range counts {
		p.seriesLocked(key)
	}
	for key, series := range p.series {
		if series.began.IsZero() {
			series.began = at
		}
		series.liveHours = series.liveHoursAt(at)
		series.lastAt, series.lastCount = at, counts[key]
	}
	p.publishLocked()
}

// burned is what the account's sessions spent from the second rise of its meter
// to the latest. The meter gives whole percents, so only at a rise is what was
// spent known, and what lies before and after is left out. The first rise may be
// none: the usage endpoint reads up to a percent more than a reply's headers. Nor
// is one since a reading from before the sessions were counted: the first
// reading after a start was saved before it.
func (s *burnSeries) burned() budget.Burned {
	var rises []burnPoint
	for i := 1; i < len(s.points); i++ {
		if was, is := s.points[i-1], s.points[i]; is.used > was.used && !was.at.Before(s.began) {
			rises = append(rises, is)
		}
	}
	if len(rises) < 3 {
		return budget.Burned{}
	}
	first, last := rises[1], rises[len(rises)-1]
	return budget.Burned{Spent: last.used - first.used, Hours: last.liveHours - first.liveHours}
}

func (p *burnTracker) publishLocked() {
	cutoff := p.clock().Add(-burnWindow)
	burned := make(map[string]budget.Burned, len(p.series))
	for key, series := range p.series {
		drop := 0
		for drop < len(series.points) && series.points[drop].at.Before(cutoff) {
			drop++
		}
		series.points = series.points[drop:]
		if spent := series.burned(); spent.Hours > 0 {
			burned[key] = spent
		}
	}
	// What was restored fades as the window it stands for passes.
	if still := 1 - float64(p.clock().Sub(p.restoredAt))/float64(burnWindow); still > 0 {
		for key, before := range p.restored {
			since := burned[key]
			burned[key] = budget.Burned{Spent: since.Spent + still*before.Spent, Hours: since.Hours + still*before.Hours}
		}
	}
	p.burned.Store(&burned)
}

// RestoreBurned goes on from what each account's sessions had spent up to at,
// as Burned gave it before a restart.
func (r *SchedulerRef) RestoreBurned(burned map[string]budget.Burned, at time.Time) {
	r.burn.restore(burned, at)
}

func (p *burnTracker) restore(burned map[string]budget.Burned, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.restored, p.restoredAt = burned, at
	p.publishLocked()
}

// NotePoolBurn keeps what a session was last measured to spend on this daemon's
// pool, and PoolBurn returns it with when that was.
func (r *SchedulerRef) NotePoolBurn(burn float64, at time.Time) {
	r.burn.mu.Lock()
	defer r.burn.mu.Unlock()
	r.burn.poolBurn, r.burn.poolBurnAt = burn, at
}

func (r *SchedulerRef) PoolBurn() (burn float64, at time.Time) {
	r.burn.mu.Lock()
	defer r.burn.mu.Unlock()
	return r.burn.poolBurn, r.burn.poolBurnAt
}

// NoteAges takes in how many chats and how many subagents run on this daemon now and
// how old they are together, 120 times an hour. SessionHours is how old one of each
// kind is on average while it runs, over their last 200 hours or so, which is as long as
// one still goes on, and until enough of them have run what that was taken for: twelve
// hours for a chat, and what it was on 2026-12-23 for a subagent. Until 2026-12-29 each
// chat counted for twelve hours however long they lasted. Most were a program's single
// questions, and an account with 92% left and 15 hours to go stood at 18 sessions (the
// owner: "This is near the end of the week for those accounts! I would expect them to be
// ramping").
func (r *SchedulerRef) NoteAges(running [2]float64, ages [2]time.Duration) {
	r.burn.mu.Lock()
	defer r.burn.mu.Unlock()
	for kind, n := range running {
		was, keep := r.burn.ages[kind], max(0, 1-n/120/200)
		r.burn.ages[kind] = budget.Burned{Spent: was.Spent*keep + ages[kind].Hours()/120, Hours: was.Hours*keep + n/120}
	}
}

func (r *SchedulerRef) SessionHours() [2]float64 {
	r.burn.mu.Lock()
	defer r.burn.mu.Unlock()
	return [2]float64{r.burn.ages[0].PerSession(12), r.burn.ages[1].PerSession(2.5)}
}

// Ages is what is behind SessionHours, for RestoreAges in the next process.
func (r *SchedulerRef) Ages() [2]budget.Burned {
	r.burn.mu.Lock()
	defer r.burn.mu.Unlock()
	return r.burn.ages
}

func (r *SchedulerRef) RestoreAges(ages [2]budget.Burned) {
	r.burn.mu.Lock()
	defer r.burn.mu.Unlock()
	r.burn.ages = ages
}

// NoteAgents takes in how many sessions of provider run on this machine now, on
// whosever account, and Agents is the average of the last 240 such counts, two hours
// of the sampler's: a reset can't be taken back, and the count of a moment is too
// often high. It is zero under ten counts, five minutes from a start.
func (r *SchedulerRef) NoteAgents(running map[account.Provider]float64) {
	r.burn.mu.Lock()
	defer r.burn.mu.Unlock()
	was := r.burn.agents
	r.burn.agents, r.burn.notes = map[account.Provider]float64{}, min(r.burn.notes+1, 240)
	for _, provider := range []account.Provider{account.ProviderClaude, account.ProviderCodex} {
		r.burn.agents[provider] = was[provider] + (running[provider]-was[provider])/float64(r.burn.notes)
	}
}

func (r *SchedulerRef) Agents(provider account.Provider) float64 {
	r.burn.mu.Lock()
	defer r.burn.mu.Unlock()
	if r.burn.notes < 10 {
		return 0
	}
	return r.burn.agents[provider]
}

// AgentCounts is the average behind Agents and of how many counts it is, for
// RestoreAgents in the next process.
func (r *SchedulerRef) AgentCounts() (agents map[account.Provider]float64, counts int) {
	r.burn.mu.Lock()
	defer r.burn.mu.Unlock()
	return maps.Clone(r.burn.agents), r.burn.notes
}

// RestoreAgents goes on from the counts of the process before this one.
func (r *SchedulerRef) RestoreAgents(agents map[account.Provider]float64, counts int) {
	r.burn.mu.Lock()
	defer r.burn.mu.Unlock()
	r.burn.agents, r.burn.notes = agents, min(max(counts, 0), 240)
}

// Burned is what the sessions on each local Claude account spent over the last
// burnWindow, by ScoreKey, in shares of that account's week.
func (r *SchedulerRef) Burned() map[string]budget.Burned { return r.burn.spending() }

func (p *burnTracker) spending() map[string]budget.Burned {
	if burned := p.burned.Load(); burned != nil {
		return *burned
	}
	return nil
}

// LiveSessionHours is the account's live session-hours the tracker has
// integrated up to at, and whether it has sampled the account at all.
func (r *SchedulerRef) LiveSessionHours(provider account.Provider, accountID string, at time.Time) (float64, bool) {
	p := &r.burn
	p.mu.Lock()
	defer p.mu.Unlock()
	series, ok := p.series[ScoreKey(provider, accountID)]
	if !ok || series.lastAt.IsZero() {
		return 0, false
	}
	return series.liveHoursAt(at), true
}
