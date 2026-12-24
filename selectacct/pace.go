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

const (
	// DefaultPacedSessionCeiling is the most live sessions a paced allowance
	// grants one account, across all its models, unless
	// SetPacedSessionCeiling says otherwise. The owner set it at 20 "to
	// start" (2026-11-20); a non-quota 429 still holds the account at 4.
	DefaultPacedSessionCeiling = 20
	paceBackpressureWindow     = 15 * time.Minute
	paceWindow                 = 2 * time.Hour
	paceMinSpan                = 30 * time.Minute
	paceMinLiveHours           = 0.5
	// paceClaimFall is a fall in the used share that only a claimed reset
	// explains. It keeps the roll, so the series starts again here.
	paceClaimFall             = 0.05
	defaultPaceWasteThreshold = 0.05
	// defaultBurnPerLive sizes the need of an account with no measured burn:
	// 1.5 points of the week per hour per live session, the middle of the
	// 2026-11-19 box readings (10 to 10.7 points an hour over 6 to 8 live).
	defaultBurnPerLive = 0.015
)

// Pace is one local account's measured weekly burn, as its owning daemon
// measured it.
type Pace struct {
	// BurnPerLive is the weekly fraction spent per hour per live session; 0 is
	// unmeasured.
	BurnPerLive float64
	// BurnNow is the account's weekly fraction spent per hour over the window.
	BurnNow float64
	// Measured is the account's own burn read over a span of at least
	// paceMinSpan: BurnNow is then a reading, 0 included, whether or not a
	// BurnPerLive could be derived (PATCHES §110). False is unmeasured.
	Measured bool
	// Source is "account", "pool" (bootstrapped from this daemon's other
	// accounts), "default" in an Allowance sized on defaultBurnPerLive, or ""
	// when BurnPerLive is unmeasured.
	Source string
	// Backpressure is the last non-quota 429 on the account; zero is none.
	Backpressure time.Time
}

// Allowance is the burndown session allowance with every input that sized it.
type Allowance struct {
	// Sessions is the burndown allowance (endgameAllowedSessions).
	Sessions int
	// Taper is the drain taper alone: ceil(Spendable/step), 1 to 4.
	Taper int
	// Paced is the raise over Taper the time left asks for; 0 is no raise.
	Paced int
	// Ceiling bounds Paced: PacedSessionCeiling(), or claudeEndgameMaxSessions
	// while Backpressured.
	Ceiling       int
	Backpressured bool
	// Needed is the live sessions that would spend Spendable by the roll.
	Needed      float64
	Spendable   float64
	HoursToRoll float64
	// ProjectedWaste is Spendable less what the account's own measured burn
	// (Pace.Measured) spends by the roll. Danger is an account so measured
	// projected to waste more than PaceWasteThreshold; inside the early-drain
	// horizon it is the pace burndown (Score.inPaceBurndown, PATCHES §110).
	ProjectedWaste float64
	Danger         bool
	Pace           Pace
}

func (s Score) allowance(now time.Time) Allowance {
	s = s.drainInputs()
	spendable := s.spendable()
	taper := int(math.Ceil(spendable / claudeEndgameSessionStep))
	if taper < 1 {
		taper = 1
	}
	if taper > claudeEndgameMaxSessions {
		taper = claudeEndgameMaxSessions
	}
	out := Allowance{Taper: taper, Ceiling: PacedSessionCeiling(), Spendable: spendable, Pace: s.Pace}
	if s.backpressured(now) {
		out.Backpressured, out.Ceiling = true, min(out.Ceiling, claudeEndgameMaxSessions)
	}
	if seconds := s.weeklyResetSecondsLeft(now); seconds > 0 {
		out.HoursToRoll = seconds / 3600
	}
	measured, on := s.Pace.BurnPerLive > 0, PacedAllowance()
	// The tracker measures local Claude accounts only; nobody has measured
	// what a session of any other burns. A reading that is not Fresh (a
	// restored seed, a fetch that keeps failing) may be hours old, so its
	// headroom is no evidence the account is behind pace. With no 5h timing
	// the 5h brake cannot act, so a guessed burn would raise unchecked: the
	// endgame sim's s5 then breaches §62's accepted forced moves.
	hasShortTiming := s.ShortWindowSeconds > 0 && s.ShortResetAfterSeconds > 0
	if on && !measured && s.Fresh && hasShortTiming && s.Provider == account.ProviderClaude && !s.Remote {
		out.Pace.BurnPerLive, out.Pace.Source = defaultBurnPerLive, "default"
	}
	sustainable := s.shortBurnSustainable()
	// The projection needs the account's own burn only: an idle account with
	// no live session-hours anywhere in the pool has no BurnPerLive, and is
	// exactly the one wasting its week.
	if out.HoursToRoll > 0 && s.Pace.Measured {
		out.ProjectedWaste = spendable - s.Pace.BurnNow*out.HoursToRoll
		out.Danger = out.ProjectedWaste > PaceWasteThreshold()
	}
	if out.HoursToRoll > 0 && out.Pace.BurnPerLive > 0 && on {
		out.Needed = spendable / out.HoursToRoll / out.Pace.BurnPerLive
		raise := roundNeededSessions(out.Needed)
		if out.Danger && out.HoursToRoll*3600 <= float64(claudeEndgameWindowSeconds) {
			// Needed counts sessions that burn without a pause, and real ones
			// pause. An account behind pace in its last day takes a session for
			// each step of the taper it has left, so the room closes as the
			// budget does (PATCHES §143).
			raise = max(raise, math.Ceil(spendable/claudeEndgameSessionStep))
		}
		if paced := int(min(raise, float64(out.Ceiling))); spendable > 0 && sustainable && !out.Backpressured && paced > taper {
			out.Paced = paced
		}
	}
	allowed := max(taper, out.Paced)
	if s.loading {
		// A chosen account is run to its limit (PATCHES §95.2): the ceiling,
		// held down by backpressure and the 5h brake like any raise.
		allowed = out.Ceiling
	}
	// Slots beyond the first need a 5h window that survives them. The drain
	// admits an account past usableForNewSession's burn projection (only the
	// short floor applies), which is right for its final task and wrong for a
	// dogpile: when the 5h window is already projected to run dry, the week
	// cannot drain faster than that window lets it, so every extra session
	// only brings the 5h wall sooner and is forced off mid-turn when it lands.
	if allowed > 1 && !sustainable {
		allowed = 1
	}
	out.Sessions = allowed
	return out
}

// backpressured reports a non-quota 429 on the account in the last 15 minutes,
// which holds it at claudeEndgameMaxSessions (PATCHES §72).
func (s Score) backpressured(now time.Time) bool {
	return !s.Pace.Backpressure.IsZero() && now.Sub(s.Pace.Backpressure) < paceBackpressureWindow
}

// roundNeededSessions is a var so the endgame sim's trade table can price
// other roundings against the shipped one.
var roundNeededSessions = math.Ceil

func (s Score) spendable() float64 {
	spendable := s.WeeklyHeadroom
	if s.Reserve > 0 && spendable > 0 {
		spendable = math.Max(0, spendable-s.Reserve)
	}
	return spendable
}

func (s Score) measuredSpendable() float64 {
	s.WeeklyHeadroom += s.weeklyDebit
	return s.spendable()
}

func (s Scheduler) MeasuredSpendable(provider account.Provider, accountID string) float64 {
	return s.score(provider, accountID).measuredSpendable()
}

// UnmeasuredRefugeeCap is the owner's original four refugees an account
// (PATCHES §67, D1), kept where no cap is measured or published.
const UnmeasuredRefugeeCap = 4

func (s Score) refugeeCap(now time.Time) int {
	if s.queueClosed || s.pinOnly {
		return 0
	}
	if !PacedAllowance() || (s.WeeklyHeadroom <= 0 && s.WeeklyResetAt.IsZero()) {
		return UnmeasuredRefugeeCap
	}
	const epsilon = 1e-9
	points := s.measuredSpendable() * 100
	slots := int(math.Floor(points/10 + epsilon))
	if hours := s.weeklyResetSecondsLeft(now) / 3600; hours > 0 && s.inBurndownWindow(now) {
		slots = max(slots, int(math.Floor(points*24/(5*hours)+epsilon)))
	}
	return slots
}

func (s Scheduler) PaceAllowance(provider account.Provider, accountID string, now time.Time) Allowance {
	return s.score(provider, accountID).allowance(now)
}

func (s Scheduler) withPaces(paces map[string]Pace) Scheduler {
	next := s
	next.paces = paces
	return next
}

var pacedAllowanceOff atomic.Bool

// SetPacedAllowance turns §72's paced allowance on or off for this process.
func SetPacedAllowance(on bool) { pacedAllowanceOff.Store(!on) }

func PacedAllowance() bool { return !pacedAllowanceOff.Load() }

var pacedSessionCeiling atomic.Int64

// SetPacedSessionCeiling sets the most sessions a paced allowance grants for
// this process; 0 restores DefaultPacedSessionCeiling.
func SetPacedSessionCeiling(sessions int) { pacedSessionCeiling.Store(int64(sessions)) }

func PacedSessionCeiling() int {
	if sessions := pacedSessionCeiling.Load(); sessions > 0 {
		return int(sessions)
	}
	return DefaultPacedSessionCeiling
}

var paceWasteThreshold atomic.Pointer[float64]

// SetPaceWasteThreshold sets the projected waste, as a fraction of the week,
// above which a measured account is in danger.
func SetPaceWasteThreshold(fraction float64) { paceWasteThreshold.Store(&fraction) }

// PaceWasteThreshold is the danger threshold, a fraction of the week.
func PaceWasteThreshold() float64 {
	if threshold := paceWasteThreshold.Load(); threshold != nil {
		return *threshold
	}
	return defaultPaceWasteThreshold
}

var earlyDrainOff atomic.Bool

// SetEarlyDrain turns PATCHES §110's pace burndown on or off for this process.
// The daemon calls it once at startup, before the first scheduler is built.
func SetEarlyDrain(on bool) { earlyDrainOff.Store(!on) }

// EarlyDrain reports whether §110's pace burndown is on.
func EarlyDrain() bool { return !earlyDrainOff.Load() }

// DefaultEarlyDrainHours is how far before its roll an account projected to
// waste budget joins the drain (PATCHES §110), unless SetEarlyDrainHours says
// otherwise. It keeps the drain off accounts whose week has days left to be
// spent by ordinary routing, so §95's loading still runs the rest of the pool.
const DefaultEarlyDrainHours = 72

var earlyDrainHours atomic.Int64

// SetEarlyDrainHours sets the early-drain horizon for this process; 0
// restores DefaultEarlyDrainHours. The daemon accepts only hours above the 24h
// roll window, where the pace burndown can act at all.
func SetEarlyDrainHours(hours int) { earlyDrainHours.Store(int64(hours)) }

// EarlyDrainHours is the early-drain horizon in hours.
func EarlyDrainHours() int {
	if hours := earlyDrainHours.Load(); hours > 0 {
		return int(hours)
	}
	return DefaultEarlyDrainHours
}

type paceTracker struct {
	mu           sync.Mutex
	series       map[string]*paceSeries
	backpressure map[string]time.Time
	now          func() time.Time
	snapshot     atomic.Pointer[map[string]Pace]
	burned       atomic.Pointer[map[string]budget.Burned]
	// restored is what each account's sessions had spent in the paceWindow up
	// to restoredAt, before a restart.
	restored   map[string]budget.Burned
	restoredAt time.Time
	// poolBurn is what a session last spent on the pool, at poolBurnAt.
	poolBurn   float64
	poolBurnAt time.Time
	// ages is the hours subagents ran, each counted by how old they were (NoteAges).
	ages budget.Burned
	// agents is the average of the last notes counts of NoteAgents.
	agents map[account.Provider]float64
	notes  int
}

type paceSeries struct {
	epoch time.Time
	// began is when its sessions were first counted.
	began     time.Time
	points    []pacePoint
	liveHours float64
	lastAt    time.Time
	lastCount int
}

type pacePoint struct {
	at        time.Time
	used      float64
	liveHours float64
}

func (p *paceTracker) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *paceTracker) seriesLocked(key string) *paceSeries {
	if p.series == nil {
		p.series = make(map[string]*paceSeries)
	}
	series := p.series[key]
	if series == nil {
		series = &paceSeries{}
		p.series[key] = series
	}
	return series
}

func (s *paceSeries) liveHoursAt(at time.Time) float64 {
	if s.lastAt.IsZero() {
		return s.liveHours
	}
	return s.liveHours + float64(s.lastCount)*at.Sub(s.lastAt).Hours()
}

func (p *paceTracker) observeScores(scheduler Scheduler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, score := range scheduler.scores {
		if score.Remote || score.Provider != account.ProviderClaude || !score.Fresh || score.MeasuredAt.IsZero() ||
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
			if last.used-used > paceClaimFall {
				series.points = nil
			} else {
				// The header and endpoint readings lag each other.
				used = math.Max(used, last.used)
			}
		}
		series.points = append(series.points, pacePoint{at: score.MeasuredAt, used: used, liveHours: series.liveHoursAt(score.MeasuredAt)})
	}
	p.publishLocked()
}

// ObserveLiveSessions records the live session count of each account, keyed
// by ScoreKey, at at. An account absent from counts has none.
func (r *SchedulerRef) ObserveLiveSessions(counts map[string]int, at time.Time) {
	r.pace.observeLive(counts, at)
}

func (p *paceTracker) observeLive(counts map[string]int, at time.Time) {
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

// NotePaceBackpressure records a non-quota throttle on the account at at.
func (r *SchedulerRef) NotePaceBackpressure(provider account.Provider, accountID string, at time.Time) {
	p := &r.pace
	p.mu.Lock()
	defer p.mu.Unlock()
	key := ScoreKey(provider, accountID)
	if !at.After(p.backpressure[key]) {
		return
	}
	if p.backpressure == nil {
		p.backpressure = make(map[string]time.Time)
	}
	p.backpressure[key] = at
	p.publishLocked()
}

func (s *paceSeries) span() (used, hours, liveHours float64, ok bool) {
	points := s.points
	if len(points) < 2 {
		return 0, 0, 0, false
	}
	first, last := points[0], points[len(points)-1]
	elapsed := last.at.Sub(first.at)
	if elapsed < paceMinSpan {
		return 0, 0, 0, false
	}
	return last.used - first.used, elapsed.Hours(), last.liveHours - first.liveHours, true
}

// burned is what the account's sessions spent from the second rise of its meter
// to the latest. The meter gives whole percents, so only at a rise is what was
// spent known, and what lies before and after is left out. The first rise may be
// none: the usage endpoint reads up to a percent more than a reply's headers. Nor
// is one since a reading from before the sessions were counted: the first
// reading after a start was saved before it.
func (s *paceSeries) burned() budget.Burned {
	var rises []pacePoint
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

func (p *paceTracker) publishLocked() {
	cutoff := p.clock().Add(-paceWindow)
	poolUsed, poolLive := 0.0, 0.0
	for _, series := range p.series {
		drop := 0
		for drop < len(series.points) && series.points[drop].at.Before(cutoff) {
			drop++
		}
		series.points = series.points[drop:]
		if used, _, live, ok := series.span(); ok {
			poolUsed += used
			poolLive += live
		}
	}
	paces := make(map[string]Pace, len(p.series)+len(p.backpressure))
	burned := make(map[string]budget.Burned, len(p.series))
	for key, series := range p.series {
		if spent := series.burned(); spent.Hours > 0 {
			burned[key] = spent
		}
		used, hours, live, ok := series.span()
		if !ok {
			continue
		}
		pace := Pace{BurnNow: used / hours, Measured: true}
		switch {
		case live >= paceMinLiveHours:
			pace.BurnPerLive, pace.Source = used/live, "account"
		case poolLive >= paceMinLiveHours:
			pace.BurnPerLive, pace.Source = poolUsed/poolLive, "pool"
		}
		paces[key] = pace
	}
	for key, at := range p.backpressure {
		pace := paces[key]
		pace.Backpressure = at
		paces[key] = pace
	}
	p.snapshot.Store(&paces)
	// What was restored fades as the window it stands for passes.
	if still := 1 - float64(p.clock().Sub(p.restoredAt))/float64(paceWindow); still > 0 {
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
	r.pace.restore(burned, at)
}

func (p *paceTracker) restore(burned map[string]budget.Burned, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.restored, p.restoredAt = burned, at
	p.publishLocked()
}

// NotePoolBurn keeps what a session was last measured to spend on this daemon's
// pool, and PoolBurn returns it with when that was.
func (r *SchedulerRef) NotePoolBurn(burn float64, at time.Time) {
	r.pace.mu.Lock()
	defer r.pace.mu.Unlock()
	r.pace.poolBurn, r.pace.poolBurnAt = burn, at
}

func (r *SchedulerRef) PoolBurn() (burn float64, at time.Time) {
	r.pace.mu.Lock()
	defer r.pace.mu.Unlock()
	return r.pace.poolBurn, r.pace.poolBurnAt
}

// NoteAges takes in how many subagents run on this daemon now and how old they are
// together, 120 times an hour. SubagentHours is how old one is on average while it
// runs, over their last 200 hours or so, which is as long as one still goes on, and
// what that was on 2026-12-23 until enough of them have run.
func (r *SchedulerRef) NoteAges(running float64, ages time.Duration) {
	r.pace.mu.Lock()
	defer r.pace.mu.Unlock()
	was, keep := r.pace.ages, max(0, 1-running/120/200)
	r.pace.ages = budget.Burned{Spent: was.Spent*keep + ages.Hours()/120, Hours: was.Hours*keep + running/120}
}

func (r *SchedulerRef) SubagentHours() float64 {
	r.pace.mu.Lock()
	defer r.pace.mu.Unlock()
	return r.pace.ages.PerSession(2.5)
}

// NoteAgents takes in how many sessions of provider run on this machine now, on
// whosever account, and Agents is the average of the last 240 such counts, two hours
// of the sampler's: a reset can't be taken back, and the count of a moment is too
// often high. It is zero under ten counts, five minutes from a start.
func (r *SchedulerRef) NoteAgents(running map[account.Provider]float64) {
	r.pace.mu.Lock()
	defer r.pace.mu.Unlock()
	was := r.pace.agents
	r.pace.agents, r.pace.notes = map[account.Provider]float64{}, min(r.pace.notes+1, 240)
	for _, provider := range []account.Provider{account.ProviderClaude, account.ProviderCodex} {
		r.pace.agents[provider] = was[provider] + (running[provider]-was[provider])/float64(r.pace.notes)
	}
}

func (r *SchedulerRef) Agents(provider account.Provider) float64 {
	r.pace.mu.Lock()
	defer r.pace.mu.Unlock()
	if r.pace.notes < 10 {
		return 0
	}
	return r.pace.agents[provider]
}

// AgentCounts is the average behind Agents and of how many counts it is, for
// RestoreAgents in the next process.
func (r *SchedulerRef) AgentCounts() (agents map[account.Provider]float64, counts int) {
	r.pace.mu.Lock()
	defer r.pace.mu.Unlock()
	return maps.Clone(r.pace.agents), r.pace.notes
}

// RestoreAgents goes on from the counts of the process before this one.
func (r *SchedulerRef) RestoreAgents(agents map[account.Provider]float64, counts int) {
	r.pace.mu.Lock()
	defer r.pace.mu.Unlock()
	r.pace.agents, r.pace.notes = agents, min(max(counts, 0), 240)
}

// Burned is what the sessions on each local Claude account spent over the last
// paceWindow, by ScoreKey, in shares of that account's week.
func (r *SchedulerRef) Burned() map[string]budget.Burned { return r.pace.spending() }

func (p *paceTracker) spending() map[string]budget.Burned {
	if burned := p.burned.Load(); burned != nil {
		return *burned
	}
	return nil
}

// LiveSessionHours is the account's live session-hours the tracker has
// integrated up to at, and whether it has sampled the account at all.
func (r *SchedulerRef) LiveSessionHours(provider account.Provider, accountID string, at time.Time) (float64, bool) {
	p := &r.pace
	p.mu.Lock()
	defer p.mu.Unlock()
	series, ok := p.series[ScoreKey(provider, accountID)]
	if !ok || series.lastAt.IsZero() {
		return 0, false
	}
	return series.liveHoursAt(at), true
}
