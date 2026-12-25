package selectacct

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

var ErrNoAccounts = errors.New("no accounts available")

type Score struct {
	AccountID              string
	Provider               account.Provider
	Headroom               float64
	ShortHeadroom          float64
	ShortResetAfterSeconds int64
	// ShortWindowSeconds is the LENGTH of the binding short window (typically
	// 5h), as opposed to how much of it is left. Needed to turn a bare
	// headroom level into a burn rate: 20% left means something very
	// different four hours before the reset than four minutes before it.
	ShortWindowSeconds int64
	// ExhaustedResetAt is when every measured window at zero headroom has
	// reset (the latest of their reset times); zero when no window is
	// exhausted. ExhaustedResetUnknown is set when an exhausted window
	// reported no reset time. Request-time exhaustion marks are separate
	// (SchedulerRef), so callers combine the two; see ExhaustionClearsAt
	// (upstream #530). Pick never reads them: they say when, not whether.
	ExhaustedResetAt      time.Time
	ExhaustedResetUnknown bool
	// windows are the ones the headroom above was read from (measure).
	windows []LimitWindow
	// WeeklyOnly marks an account whose provider publishes a weekly meter and
	// NO short window at all -- Codex since OpenAI dropped the 5h bucket
	// around 2026-07-12. Set only where the window set was actually read and
	// found to be weekly-only, never inferred downstream from
	// ShortWindowSeconds == 0. A weekly-only account's ShortHeadroom is its
	// week, so the new-session floor guards the week. A Claude account with
	// no `five_hour` reading is also missing a short window but is not
	// weekly-only: it keeps the Claude rules, and its ShortHeadroom is 1,
	// because no 5h reading means no 5h constraint was read, not that the
	// week stands in for one (scoreFromLimitWindows).
	WeeklyOnly bool
	// Remote marks an account that lives on a PEER daemon rather than this
	// one. Both are ranked by the same comparator, and an agent on this machine
	// prefers its own (budget.Offer.SeenHere).
	Remote bool
	// PeerVerdict is the owning daemon's own NewSessionVerdict for a Remote
	// score (PATCHES §31). Whether it takes a new session is READ from it, never
	// re-derived from published numbers: the peer counted live
	// sessions and applied reserves this daemon cannot see (the 2026-09-27
	// incident). Ignored on a local score.
	PeerVerdict *NewSessionVerdict
	// Reserve is the fraction of this account's WEEKLY budget held back from
	// the pool for its owner's own use. Zero for the ordinary pooled account.
	//
	// This is a holdout, not a safety margin: an account whose weekly budget
	// the pool is free to spend to the floor leaves its owner with nothing
	// when the pool runs dry -- including nothing to diagnose the pool with.
	// Reserving a sliver of the one account a person can log into directly is
	// what makes that recoverable.
	Reserve  float64
	Sessions int
	// LiveSessions is the account's current concurrency (sessions with
	// in-flight work), set at pick time from WithLiveSessionCounts, by which the
	// budget model counts. Sessions above counts sessions PARKED on the account
	// and only breaks a tie.
	LiveSessions int
	ModelScores  map[string]Score
	// MissingModelSupport describes what an omitted model quota bucket means
	// for this account (upstream #467). The zero value defers to the provider
	// default (DefaultMissingModelSupport), so seed, fallback and
	// exhaustion-mark scores built without usage telemetry keep the
	// provider's meaning. Adapters with better evidence set Unsupported or
	// Unknown explicitly.
	MissingModelSupport ModelSupport
	// WeeklyHeadroom is what is left of the binding week for this score's
	// traffic class, less the live debit where score() applies it. Set for any
	// provider that publishes a week.
	WeeklyHeadroom float64
	// WeeklyRemaining is the account's MEASURED weekly budget left, with no live
	// debit. The owner's holdout is a hard limit that evicts warm sessions, so it
	// is judged on what was measured, never on an estimate. Zero means unmeasured
	// and fails open, like belowWeeklyReserve.
	WeeklyRemaining float64
	// WeeklyResetAt is the wall-clock instant the binding weekly window rolls
	// over. An absolute time, not a captured duration: scores are carried
	// forward as seeds when usage fetches fail, and a frozen countdown would
	// outlive the window it counted. Zero means no weekly reading: carried legacy
	// seeds, optimistic defaults, and any provider publishing no weekly window.
	WeeklyResetAt time.Time
	// WeeklyUnstarted marks a binding weekly window that has not started: its
	// reading gives the window's whole length as left. The daemon sends such an
	// account a turn of its own (PATCHES §90). Set only where the windows are read
	// (scoreFromLimitWindows), never rebuilt from WeeklyResetAt, which is
	// anchored when the score was built, not when the window was read. A
	// missing or unread window is not unstarted.
	WeeklyUnstarted bool
	// ResetHeldUntil is when the account's unclaimed saved usage-limit reset
	// (cedar_ember, PATCHES §46) that clears the general week expires. It is kept
	// from one reading to the next (resetHeldUntil in internal/proxy), so that the
	// expiry is known while the block that names it cannot be read. Zero means no
	// such reset. Nothing ranks on it: the budget model has the resets themselves.
	ResetHeldUntil time.Time
	// Fresh marks a score computed from a successful, current usage fetch, as
	// opposed to a seed carried forward from the previous scheduler (fetch
	// failed/stale) or a request-time exhaustion mark. Expiry reconciliation
	// uses it to tell "fresh evidence re-confirmed exhausted" apart from "old
	// zero score dragged along".
	Fresh bool
	// MeasuredAt is when the usage reading behind this score was taken: the
	// moment its fetch STARTED, which for windows served from the usage-window
	// cache is the cache entry's own time, not the time of the publish that
	// carries them. Exhaustion-mark reconciliation orders on it
	// (SchedulerRef.markNewerThanEvidenceLocked): headroom read before a 429
	// is not evidence the 429 is over. Zero means unknown -- a score built
	// outside the daemon's usage paths -- and falls back to the order in which
	// the publish began. A model pool's score inherits its account's.
	MeasuredAt time.Time
	// FableSpent is the used fraction, 0..1, of the account's own Fable weekly
	// meter: the oauth-apps-weekly window, not the general week the Fable pool
	// also reads. Zero is untouched OR unknown. Set on the account score; its
	// model pools inherit it (inheritAccountFacts). Published, and ranked on by
	// nothing (fable_week_hold.go).
	FableSpent float64
	// FableWeekHold is the share of the account's week, 0..0.5, that its unspent
	// Fable meter still needs (claudeFableWeekHold). Zero is no Fable meter, an
	// unread or elapsed one, or a spent one. Published, and ranked on by nothing.
	FableWeekHold float64
	// Budget is what the account holds by its last reading (PATCHES §146): a
	// local account's from the table WithBudgets attached, a peer's from its
	// row. Nil is no current reading, which is neither empty nor full.
	Budget      *budget.Account
	queueClosed bool
	// pinOnly marks one of this daemon's own accounts that takes pinned
	// sessions only (PATCHES §98, WithPinOnlyAccounts).
	pinOnly bool
	// quotaPool is set by the scheduler that reads the score: the pool of the
	// turns it ranks for.
	quotaPool string

	// shortDebit is what ApplyLiveDebit took off ShortHeadroom. The gate adds it
	// back to read the measured meter (gate). Unexported: no JSON or wire effect.
	shortDebit float64

	// accountWeeklyResetAt is the ACCOUNT's weekly roll on a model pool's
	// score (inheritAccountFacts), whose own WeeklyResetAt may be a meter with
	// its own reset (Fable). The holdout is a fraction of the account's week,
	// so its final-day release (reserveReleased) is timed on this roll. Zero on
	// an account score, which reads its own WeeklyResetAt.
	accountWeeklyResetAt time.Time

	// asOf is the time a scheduler on a clock of its own read the score at
	// (Scheduler.WithClock); zero on the wall clock.
	asOf time.Time
}

// ModelSupport is the provider-normalized meaning of an omitted model quota
// bucket.
type ModelSupport uint8

const (
	// ModelSupportProviderDefault resolves through DefaultMissingModelSupport.
	ModelSupportProviderDefault ModelSupport = iota
	// ModelSupportUnsupported excludes the account from a pool it lacks.
	ModelSupportUnsupported
	// ModelSupportUnknown keeps the account eligible on its account-level score.
	ModelSupportUnknown
)

// DefaultMissingModelSupport is the provider table for scores that do not
// declare MissingModelSupport (upstream #467, with this fork's table).
//
// Claude publishes a per-model bucket only where the model has a limit of its
// own. Today that is Fable alone (the Fable limit); Opus and Sonnet spend
// the general 5h/7d budget and their buckets come back null, and a setup token
// cannot read the usage endpoint at all (PATCHES §24). Absence there is "no
// separate limit" or "unknown", never proof the account cannot serve a pool
// another account exposes, so it defaults to Unknown. Every other provider
// treats absence as unsupported.
//
// Upstream's table does not mark Claude Unknown. Keeping it Unknown here is
// what lets Opus and Sonnet route on the account-wide budget (§24); a
// caller that reads this table -- upstream's Claude retry evidence among them
// -- must not see a missing Opus bucket as an account that cannot serve Opus.
func DefaultMissingModelSupport(provider account.Provider) ModelSupport {
	if provider == account.ProviderClaude {
		return ModelSupportUnknown
	}
	return ModelSupportUnsupported
}

// missingModelSupport resolves the score's declaration through the provider
// table.
func (s Score) missingModelSupport() ModelSupport {
	if s.MissingModelSupport != ModelSupportProviderDefault {
		return s.MissingModelSupport
	}
	return DefaultMissingModelSupport(s.Provider)
}

type Scheduler struct {
	// poolsEqual: no account is preferred for being local (WithEqualPools).
	poolsEqual    bool
	scores        map[string]Score
	sessionCounts map[string]int
	// liveSessionCounts is per-account CURRENT concurrency (sessions with
	// in-flight work), distinct from sessionCounts (sessions parked on the
	// account, which only grow).
	liveSessionCounts map[string]int
	liveDebits        map[string]int
	// reserves is the weekly holdout per account, keyed the way the operator
	// configured it: a bare account ID, a ScoreKey, or one of the account's
	// aliases (its login email or label -- see accountAliases). Absent means
	// the account is fully poolable.
	reserves map[string]float64
	// accountAliases maps ScoreKey(provider, id) to the other names an
	// operator may use for that account in configuration. A Codex account
	// enrolled with owner claims is keyed "codex-owner-<hash>", so a holdout
	// written against its login email would otherwise silently stop applying
	// the day the account is re-enrolled -- failing open with no error.
	accountAliases map[string][]string
	// machineID identifies the client machine this pick is for, and machines
	// answers questions about which machines are bound to or holding an
	// account. Both are empty/nil for callers that are not routing a remote
	// client (sr auto-switch rotates a local profile and has no machine), and
	// every machine-aware term is skipped in that case -- absence means "no
	// opinion", never "ineligible".
	machineID string
	machines  MachineView
	// capacity is one (model, service tier) pool's consecutive capacity
	// failures per ScoreKey, attached by WithCapacityMarks at pick time (see
	// capacity.go). Absent means no account is shedding that pool. Every
	// With* copies the struct, so the table rides along untouched.
	capacity map[string]int
	// quotaPool is the ModelKey ForModel narrowed the scheduler to.
	quotaPool string
	// budgets is what this daemon's own accounts hold, keyed by ScoreKey
	// (WithBudgets).
	budgets        map[string]*budget.Account
	closedAccounts map[string]bool
	// pinOnly is this daemon's own accounts that take pinned sessions only,
	// keyed by bare account ID (WithPinOnlyAccounts, PATCHES §98).
	pinOnly map[string]bool
	// now is the clock, nil for the wall clock (WithClock).
	now func() time.Time
}

// MachineView answers the two machine-scoped questions selection needs, without
// the scheduler taking a dependency on where that state lives. The proxy backs
// it with a file-backed binding store and an in-memory lease table; tests pass
// fakes.
//
// A nil MachineView means the caller has no machine policy at all, and every
// account is eligible. That is the fail-open direction, and it is deliberate: a
// bookkeeping fault must never be able to refuse traffic.
type MachineView interface {
	// Bindings lists machine IDs that have used this account inside the
	// rolling window, oldest binding first.
	Bindings(provider account.Provider, accountID string) []string
	// LeaseHolder names the machine currently holding this account, if any.
	// An expired lease reports no holder.
	LeaseHolder(provider account.Provider, accountID string) (string, bool)
}

// MaxMachinesPerAccount is the rolling-window cap on distinct machines per
// account. The operator's own machines count: the upstream provider cannot
// distinguish them from anyone else's, so neither does this.
const MaxMachinesPerAccount = 6

// WithMachine returns a scheduler that ranks for a specific client machine.
// Follows the same immutable-copy shape as WithSessionCounts and friends.
func (s Scheduler) WithMachine(machineID string, view MachineView) Scheduler {
	next := s
	next.machineID = strings.TrimSpace(machineID)
	next.machines = view
	return next
}

// MachineActive reports whether machine-aware ranking applies at all, exported
// for the same reason UsableForNewSession is: callers that need to know whether
// the machine term is in play must ask the scheduler rather than re-deriving it
// from the policy and the caller's arguments. Those two answers drifted once
// already -- the board passed a machine ID a forwarding daemon's policy did not
// honour, and ranked on bindings the router had stopped consulting.
func (s Scheduler) MachineActive() bool {
	return s.machineActive()
}

// machineActive reports whether machine-aware ranking applies at all.
func (s Scheduler) machineActive() bool {
	return s.machines != nil && s.machineID != ""
}

func (s Scheduler) bindingsFor(acct account.Account) []string {
	if !s.machineActive() {
		return nil
	}
	return s.machines.Bindings(acct.Provider, acct.ID)
}

// machineBound reports whether this machine already occupies one of the
// account's slots, so routing here costs nothing.
func (s Scheduler) machineBound(acct account.Account) bool {
	for _, id := range s.bindingsFor(acct) {
		if id == s.machineID {
			return true
		}
	}
	return false
}

// MachineRefusal explains why this account is unavailable to this machine, or
// returns ok=true when it is available. Selection never drops candidates on
// this basis -- it sorts them last -- so that the caller can decide whether to
// enforce, and can report a cause instead of a bare 503.
func (s Scheduler) MachineRefusal(acct account.Account) (reason string, refused bool) {
	if !s.machineActive() {
		return "", false
	}
	if holder, held := s.machines.LeaseHolder(acct.Provider, acct.ID); held && holder != s.machineID {
		return "account is held by machine " + holder + " (one machine per account at a time)", true
	}
	bindings := s.bindingsFor(acct)
	if len(bindings) >= MaxMachinesPerAccount && !s.machineBound(acct) {
		return "account has reached " + strconv.Itoa(MaxMachinesPerAccount) +
			" machines in the rolling window and this machine is not one of them", true
	}
	return "", false
}

// machineAllows is MachineRefusal as a sort key.
func (s Scheduler) machineAllows(acct account.Account) bool {
	_, refused := s.MachineRefusal(acct)
	return !refused
}

// There is deliberately no flat headroom floor any more.
//
// MinNewSessionHeadroom used to require 40% of the short window before an
// account could take a new session, and three separate copies of that rule
// existed (here, cmd/subrouter, internal/proxy) which did not agree with each
// other. All of them refused capacity the pool actually had: an account is
// either about to run out -- which is a RATE question the burn projection
// answers -- or it is not, and a level says nothing about which. On a weekly
// window it was strictly destructive, forfeiting the last 40% of a budget that
// expires at the roll.
//
// What remains is a thin exhaustion floor (MinShortHeadroomFloor) plus the burn
// rate where the window's timing is known. Ranking is the budget model's.
// Eligibility answers "can this account survive a session starting now", and
// nothing else.

// WithEqualPools ranks a peer's accounts and this daemon's own alike: its own do
// not count double, and no tie goes to an account for being local. It is for a
// turn whose agent runs on another machine, to which every box's accounts are the
// same (PATCHES §153).
func (s Scheduler) WithEqualPools() Scheduler {
	s.poolsEqual = true
	return s
}

// PoolsEqual reports whether s was made by WithEqualPools.
func (s Scheduler) PoolsEqual() bool { return s.poolsEqual }

// ShortBurnTolerance is how much of the projected overspend is forgiven: 1.0
// refuses an account whose current burn, carried to the reset, would spend
// more than it has left. Above 1.0 tolerates accounts projected to run out
// early, on the theory that they will slow down.
const ShortBurnTolerance = 1.0

// shortBurnMinElapsedFraction floors the elapsed window used to infer a burn
// rate, so the projection is not computed off a few seconds of evidence.
const shortBurnMinElapsedFraction = 0.2

// MinShortHeadroomFloor is an absolute backstop under the rate rule. However
// close the reset is, an account with almost nothing left should not be
// handed a new session -- the reset is a promise about the future, and the
// next few requests happen now.
const MinShortHeadroomFloor = 0.05

// ScoreKey is the scheduler's identity for an account. A Codex account's ID is
// its bare email and a Claude account's ID is its profile name, which can also
// be an email, so the same string routinely identifies one account per
// provider (e.g. lawrence@cmux.com exists as both a Codex account and a Claude
// profile). Keying scores by the bare ID alone lets one provider's score
// silently overwrite the other's; scoping the key by provider keeps them
// distinct.
func ScoreKey(provider account.Provider, accountID string) string {
	if provider == "" {
		provider = account.ProviderCodex
	}
	return string(provider) + "\x00" + accountID
}

func NewScheduler(scores []Score) Scheduler {
	byID := make(map[string]Score, len(scores))
	for _, score := range scores {
		byID[ScoreKey(score.Provider, score.AccountID)] = score
	}
	return Scheduler{scores: byID}
}

func (s Scheduler) WithScore(score Score) Scheduler {
	// Copy-then-modify, never a fresh literal. A literal silently drops every
	// field it forgets to name: machineID and machines were already being lost
	// this way, harmless only because WithMachine happens to run last in the
	// live chain. Copying makes each builder's blast radius the field it sets.
	next := s
	next.scores = make(map[string]Score, len(s.scores)+1)
	for key, existing := range s.scores {
		next.scores[key] = existing
	}
	next.scores[ScoreKey(score.Provider, score.AccountID)] = score
	return next
}

// WithSessionCounts attaches parked-session counts per account. Keys may be
// ScoreKey(provider, id) -- what the proxy supplies, so a Codex account and a
// Claude profile sharing an email do not damp each other's placement -- or a
// bare account ID; score() reads the ScoreKey first and falls back to the bare
// ID.
//
// Copy-then-modify, never a fresh literal: a literal here dropped reserves,
// liveSessionCounts and the machine view, which erased the holdout on every
// failover pick built as ForModel(...).WithReserves(...).WithSessionCounts(...).
func (s Scheduler) WithSessionCounts(counts map[string]int) Scheduler {
	next := s
	next.sessionCounts = map[string]int{}
	for accountKey, count := range counts {
		next.sessionCounts[accountKey] = count
	}
	return next
}

// WithReserves attaches per-account weekly holdouts, keyed as configured: a
// bare account ID, a ScoreKey, or an account alias (login email or label, see
// WithAccountAliases). An account listed here stops taking new sessions once
// its weekly budget falls to the reserve, except in the last day before its
// weekly roll, when the reserve is lifted (reserveReleased).
func (s Scheduler) WithReserves(reserves map[string]float64) Scheduler {
	next := s
	next.reserves = map[string]float64{}
	for accountKey, fraction := range reserves {
		next.reserves[accountKey] = fraction
	}
	return next
}

// WithAccountAliases records, for each account, the names other than its ID
// that an operator may use for it in configuration: its email when that
// differs from the ID, its label, and the login email a Codex display label
// carries ("lawrence@example.com [pro]"). Reserves resolve through them, so a
// holdout keyed by email keeps holding when the account's ID becomes an opaque
// "codex-owner-<hash>". SchedulerRef.Get attaches the aliases of the accounts
// it was last synced with; a scheduler built without them resolves reserves by
// ID alone, which is the pre-alias behaviour.
func (s Scheduler) WithAccountAliases(accounts []account.Account) Scheduler {
	next := s
	next.accountAliases = AccountAliases(accounts)
	return next
}

// withAccountAliasMap attaches an alias map built by AccountAliases without
// copying it. The map must not be mutated afterwards.
func (s Scheduler) withAccountAliasMap(aliases map[string][]string) Scheduler {
	next := s
	next.accountAliases = aliases
	return next
}

// AccountAliases builds the alias table WithAccountAliases attaches, keyed by
// ScoreKey(provider, id).
func AccountAliases(accounts []account.Account) map[string][]string {
	if len(accounts) == 0 {
		return nil
	}
	out := make(map[string][]string, len(accounts))
	for _, acct := range accounts {
		id := strings.TrimSpace(acct.ID)
		if id == "" {
			continue
		}
		if aliases := OtherNames(id, acct.Email, acct.Label); len(aliases) > 0 {
			key := ScoreKey(acct.Provider, id)
			out[key] = append(out[key], aliases...)
		}
	}
	return out
}

// OtherNames are the names but its ID by which a person knows an account: its
// email, its label, and the login that the label begins with. Lists show the label
// of a Codex account whose ID and email are an opaque "codex-owner-<hash>".
func OtherNames(id, email, label string) []string {
	var names []string
	for _, name := range []string{email, label, labelLoginName(label)} {
		name = strings.TrimSpace(name)
		if name != "" && !strings.EqualFold(name, id) && !slices.ContainsFunc(names, func(known string) bool { return strings.EqualFold(known, name) }) {
			names = append(names, name)
		}
	}
	return names
}

// labelLoginName strips a trailing bracketed qualifier from a display label:
// "lawrence@example.com [pro]" and "lawrence@example.com [workspace 1a2b3c4d]"
// both name the login lawrence@example.com.
func labelLoginName(label string) string {
	label = strings.TrimSpace(label)
	if !strings.HasSuffix(label, "]") {
		return ""
	}
	open := strings.LastIndex(label, " [")
	if open <= 0 {
		return ""
	}
	return strings.TrimSpace(label[:open])
}

// reserveFor resolves an account's holdout: the ScoreKey, then the bare ID,
// then each alias (case-insensitively -- emails are). The first configured
// match wins.
func (s Scheduler) reserveFor(provider account.Provider, accountID string) float64 {
	if len(s.reserves) == 0 {
		return 0
	}
	key := ScoreKey(provider, accountID)
	if fraction, ok := s.reserves[key]; ok {
		return fraction
	}
	if fraction, ok := s.reserves[accountID]; ok {
		return fraction
	}
	for _, alias := range s.accountAliases[key] {
		if fraction, ok := s.reserves[alias]; ok {
			return fraction
		}
		for configured, fraction := range s.reserves {
			if strings.EqualFold(configured, alias) {
				return fraction
			}
		}
	}
	return 0
}

// countFor reads a per-account count keyed by ScoreKey, falling back to the
// bare account ID for callers that still key by ID.
func countFor(counts map[string]int, key, accountID string) int {
	if count, ok := counts[key]; ok {
		return count
	}
	return counts[accountID]
}

// WithLiveSessionCounts attaches per-account current-concurrency counts
// (sessions with in-flight work right now), by which the budget model counts. Keys may be
// ScoreKeys or bare account IDs, like WithSessionCounts.
func (s Scheduler) WithLiveSessionCounts(counts map[string]int) Scheduler {
	next := s
	next.liveSessionCounts = map[string]int{}
	for accountKey, count := range counts {
		next.liveSessionCounts[accountKey] = count
	}
	return next
}

// WithClosedAccounts attaches the local accounts, keyed by ScoreKey, whose
// admission queue is closed: they take no new session and no refugee, and
// every session already on them stays. The map must not be mutated
// afterwards.
func (s Scheduler) WithClosedAccounts(closed map[string]bool) Scheduler {
	next := s
	next.closedAccounts = closed
	return next
}

// ForModel narrows scoring to a model's dedicated quota pool when one exists.
// If the model maps to no known pool (the common case: regular models), the
// base scheduler is returned unchanged so account-wide quota is used. When a
// pool exists but a given account lacks it, an account whose missing-bucket
// support is Unknown -- by default a Claude account
// (DefaultMissingModelSupport) -- is scored on its account-wide budget; any
// other account scores zero so it is not picked for a model it cannot serve.
func (s Scheduler) ForModel(model string) Scheduler {
	key := ModelKey(model)
	// Set before the early return: Opus and Sonnet publish no pool of their
	// own (absentPoolInheritsAccountScore), so that return is the usual Opus
	// path.
	s.quotaPool = key
	if key == "" || !s.hasModelScore(key) {
		return s
	}
	// Copy-then-modify: a literal here dropped reserves, the alias table and
	// the machine view, so WithReserves(...).ForModel(...) quietly released
	// the owner's holdout for exactly the model pool that was busy.
	next := s
	next.scores = make(map[string]Score, len(s.scores))
	for scoreKey, score := range s.scores {
		modelScore, ok := score.ModelScores[key]
		if !ok {
			if score.missingModelSupport() == ModelSupportUnknown {
				modelScore = score
				modelScore.ModelScores = nil
			} else {
				modelScore = Score{AccountID: score.AccountID, Provider: score.Provider, Headroom: 0, ShortHeadroom: 0}
			}
		}
		next.scores[scoreKey] = inheritAccountFacts(modelScore, score)
	}
	return next
}

// absentPoolInheritsAccountScore reports whether an account of this provider
// that publishes no window for a model pool is, by default, governed for that
// model by its account-wide windows -- rather than being unable to serve a
// pool another account exposes. It is DefaultMissingModelSupport's answer, for
// the call sites that hold only a provider (an exhaustion-mark key); where a
// score is in hand, its own declaration (Score.missingModelSupport) decides.
func absentPoolInheritsAccountScore(provider account.Provider) bool {
	return DefaultMissingModelSupport(provider) == ModelSupportUnknown
}

// inheritAccountFacts carries the ACCOUNT-level properties of a score into its
// model-scoped view.
//
// A model pool narrows which QUOTA a request draws from. It does not move the
// account to a different machine, repeal its weekly roll, or release its
// owner's holdout -- those are facts about the account, and a sub-score that
// silently redefines them makes the router answer a different question than
// the one it was asked.
//
// The weekly window is the one that broke in production: providers publish
// per-model windows with no reset time, and a sub-score without the account's roll
// knew nothing of the week.
//
// Inheriting it cannot resurrect a model-exhausted account: Headroom and
// ShortHeadroom stay model-scoped, and exhausted() reads those.
func inheritAccountFacts(modelScore, accountScore Score) Score {
	if modelScore.WeeklyResetAt.IsZero() {
		modelScore.WeeklyResetAt = accountScore.WeeklyResetAt
		modelScore.WeeklyHeadroom = accountScore.WeeklyHeadroom
	}
	// Remote decides local-vs-peer preference; a model sub-score that drops it
	// silently relocates a peer account into the local pool.
	modelScore.Remote = accountScore.Remote
	// Reserve is the owner's holdout. Losing it inside a model pool is how a
	// reserve that holds everywhere else quietly stops holding for the one
	// model that is actually busy.
	modelScore.Reserve = accountScore.Reserve
	// The holdout is a fraction of the ACCOUNT's week, so it is judged on the
	// account's measured remainder whichever model pool is asking, and lifted
	// on the account's roll (reserveReleased).
	modelScore.WeeklyRemaining = accountScore.WeeklyRemaining
	modelScore.accountWeeklyResetAt = accountScore.WeeklyResetAt
	// WeeklyOnly describes the provider's published window set, not the model's.
	modelScore.WeeklyOnly = accountScore.WeeklyOnly
	// The Fable meter is the account's, and so is the share of the week that it
	// needs.
	modelScore.FableSpent = accountScore.FableSpent
	modelScore.FableWeekHold = accountScore.FableWeekHold
	// The proxy stamps the provider on the account score only.
	modelScore.Provider = accountScore.Provider
	// So it does the expiry of the saved reset.
	modelScore.ResetHeldUntil = accountScore.ResetHeldUntil
	// A pool is a slice of its account's usage reading, not a reading of its
	// own, and the proxy marks the account score alone.
	modelScore.Fresh = accountScore.Fresh
	return modelScore
}

// HasModelPool reports whether the model maps to a dedicated quota pool present
// on at least one scored account.
func (s Scheduler) HasModelPool(model string) bool {
	key := ModelKey(model)
	return key != "" && s.hasModelScore(key)
}

// HasModelPoolFor reports whether a model pool is present within one provider's
// scores. Pool names are not globally authoritative: two providers can expose
// the same model spelling while grouping quota differently.
func (s Scheduler) HasModelPoolFor(provider account.Provider, model string) bool {
	if provider == "" {
		provider = account.ProviderCodex
	}
	key := ModelKey(model)
	if key == "" {
		return false
	}
	for _, score := range s.scores {
		if score.Provider != provider {
			continue
		}
		if _, ok := score.ModelScores[key]; ok {
			return true
		}
	}
	return false
}

func (s Scheduler) hasModelScore(key string) bool {
	for _, score := range s.scores {
		if _, ok := score.ModelScores[key]; ok {
			return true
		}
	}
	return false
}

// Pick chooses an account for placing work (a new session, a failover retry): the
// first by the one comparator (compare in explain.go), so Pick and Explain cannot
// disagree.
func (s Scheduler) Pick(candidates []account.Account) (account.Account, error) {
	sorted, err := s.rankAt(candidates, s.clock())
	if err != nil {
		return account.Account{}, err
	}
	return sorted[0], nil
}

func (s Scheduler) UsableForNewSession(provider account.Provider, accountID string) bool {
	return s.score(provider, accountID).usableForNewSession()
}

// UsableForStickySession reports whether an IDLE session already assigned to
// this account may stay on it. It is the same eligibility predicate as
// UsableForNewSession -- one rule, not a second retention threshold -- read on
// the MEASURED score instead of the live-debited one. The debit floors headroom
// at 0.01, so on any busy account it sits below MinShortHeadroomFloor and would
// evict the session the debit was only meant to steer new picks away from (a
// Codex account at 30% moved every idle session after ~15 routed requests).
//
// Warm sessions never consult this: they move only when Evicted (PATCHES.md
// section 20).
func (s Scheduler) UsableForStickySession(provider account.Provider, accountID string) bool {
	return s.measuredScore(provider, accountID).usableForNewSession()
}

func (s Scheduler) Exhausted(provider account.Provider, accountID string) bool {
	return s.score(provider, accountID).exhausted()
}

// Evicted reports whether an account must give up its sessions: a window is
// spent (Exhausted) or its weekly budget has reached the owner's holdout.
//
// The holdout is a HARD limit, the same as a spent 5h or weekly window: a
// session already on the account is evicted when it gets there, and nothing
// new is started on it. It is otherwise only a new-session refusal
// (usableForNewSession), which a warm session never consults -- so a long
// conversation would spend the holdout down to the real weekly limit.
//
// Exhausted is kept separate on purpose: it also drives exhaustion-mark
// lifecycles and "which window died" reporting, where a holdout is not a dead
// window.
func (s Scheduler) Evicted(provider account.Provider, accountID string) bool {
	return s.score(provider, accountID).evicted()
}

// QueueClosed reports whether the account's admission queue is closed to new
// sessions and refugees (PATCHES §72). Never a reason to move a session.
func (s Scheduler) QueueClosed(provider account.Provider, accountID string) bool {
	return s.score(provider, accountID).queueClosed
}

// InHoldout reports whether an account's weekly budget has reached its
// owner's holdout.
func (s Scheduler) InHoldout(provider account.Provider, accountID string) bool {
	return s.score(provider, accountID).inHoldout()
}

// LookupScore returns the stored score for an account and whether one is known.
//
// ScoreFor deliberately substitutes an optimistic default (fully healthy) for an
// unknown account, which is right for seeding a refresh but wrong for reporting:
// published as-is it asserts that an account the scheduler has never scored is
// at full capacity. Reporters -- notably the usage-status endpoint -- use this
// instead and omit the field entirely when ok is false, so absent means unknown
// rather than healthy.
func (s Scheduler) LookupScore(provider account.Provider, accountID string) (Score, bool) {
	score, ok := s.scores[ScoreKey(provider, accountID)]
	return score, ok
}

// KnownScore returns the measured score (measuredScore: no live debit, with
// the session counts and holdout the scheduler was built with) and whether a
// usage refresh or an exhaustion mark produced one. An unknown account reads
// as fully healthy, which status views must not mistake for measured quota
// (upstream #600).
func (s Scheduler) KnownScore(provider account.Provider, accountID string) (Score, bool) {
	_, ok := s.scores[ScoreKey(provider, accountID)]
	return s.measuredScore(provider, accountID), ok
}

func selectionTier(acct account.Account, score Score, now time.Time) int {
	if acct.AuthMode == account.AuthModeOAuth && score.routableForNewSession(now) {
		return 0
	}
	if acct.AuthMode == account.AuthModeAPIKey {
		return 1
	}
	// A holdout account ranks with the exhausted ones: when nothing is
	// routable, Pick falls back to this tier, and starting a session inside
	// the owner's holdout is exactly what the holdout forbids.
	if acct.AuthMode == account.AuthModeOAuth && !score.evicted() && !score.queueClosed && !score.pinOnly {
		return 2
	}
	if acct.AuthMode == account.AuthModeOAuth {
		return 3
	}
	return 4
}

// SecondsToWeeklyReset is how long until this account's weekly window rolls,
// taking whatever is left with it. False means no weekly window, or one whose
// deadline has already elapsed.
func (s Score) SecondsToWeeklyReset(now time.Time) (float64, bool) {
	seconds := s.weeklyResetSecondsLeft(now)
	if seconds <= 0 {
		return 0, false
	}
	return seconds, true
}

func (s Scheduler) ScoreFor(provider account.Provider, accountID string) Score {
	if score, ok := s.scores[ScoreKey(provider, accountID)]; ok {
		return score
	}
	return Score{AccountID: accountID, Provider: provider, Headroom: 1, ShortHeadroom: 1}
}

// WithLiveDebits attaches per-account routed-request counts accumulated since
// the last usage refresh. score() debits LiveDebitPerRequest of headroom per
// routed request, so between refreshes the scheduler sees its OWN traffic
// draining the snapshot instead of herding every pick onto the same account.
// Keys are ScoreKey(provider, accountID); a bare account ID is read as a
// fallback, like WithSessionCounts.
func (s Scheduler) WithLiveDebits(debits map[string]int) Scheduler {
	next := s
	next.liveDebits = debits
	return next
}

// SessionSpreadWeight is how much one session CURRENTLY RUNNING on an account
// discounts its ranking value: one session costs ~13%, two ~23%, four ~37%.
const SessionSpreadWeight = 0.15

// spreadAdjusted discounts a headroom by the account's LIVE concurrency, where the
// budget model has left two accounts tied. Live, not lifetime: Score.Sessions
// counts every sticky assignment ever written to the session store, which is never
// pruned. Ranking only: Headroom and ShortHeadroom gate usableForNewSession, and an
// open session has spent nothing yet.
func (s Score) spreadAdjusted(value float64) float64 {
	if s.LiveSessions <= 0 {
		return value
	}
	return value / (1 + SessionSpreadWeight*float64(s.LiveSessions))
}

// score is the scheduler's working view of an account: the measured score plus
// the live debit for requests routed since the last usage refresh. Ranking and
// new-session eligibility read this; anything that EVICTS work reads
// measuredScore or a debit-free field (WeeklyRemaining) instead.
func (s Scheduler) score(provider account.Provider, accountID string) Score {
	score := s.measuredScore(provider, accountID)
	if score.Remote {
		// Our live debits count requests WE routed to OUR accounts. A peer
		// account arrives already debited for the targeted turns this daemon
		// sent it since the peer's body (decisionCandidates, ApplyLiveDebit);
		// its owner's live counts ride in its verdict.
		return score
	}
	return ApplyLiveDebit(score, countFor(s.liveDebits, ScoreKey(provider, accountID), accountID))
}

// ApplyLiveDebit takes count routed requests' worth of LiveDebitPerRequest off
// a score's headroom, short headroom and weekly headroom: the one debit, for a
// local account (Scheduler.score) and for a peer account this daemon routed
// targeted turns to since the peer's usage body was read (PATCHES §31, R3 F-E:
// without it every local account sank as it was used while a peer account
// stood at its measured value until the next body, and the ranking tilted to
// the peer between sweeps).
//
// A soft, self-correcting signal: it reorders picks and can push an account
// below the new-session threshold, but never onto (or off of) the exhaustion
// floor: routing our own optimism into an account is recoverable; falsely
// marking it exhausted, or resurrecting a genuinely exhausted one, is not.
func ApplyLiveDebit(score Score, count int) Score {
	if count <= 0 {
		return score
	}
	debit := LiveDebitPerRequest * float64(count)
	short := score.ShortHeadroom
	if score.Headroom > 0.01 {
		score.Headroom = math.Max(0.01, score.Headroom-debit)
	}
	// A Claude account with no 5h reading holds ShortHeadroom at 1 because no
	// 5h constraint was read (scoreFromLimitWindows), so there is no window for
	// the debit to model, and debiting it would refuse the account at the floor
	// after 48 requests between readings. The headroom and weekly debits still
	// spread load across it.
	if score.ShortHeadroom > 0.01 && !(score.Provider == account.ProviderClaude && score.ShortWindowSeconds <= 0) {
		score.ShortHeadroom = math.Max(0.01, score.ShortHeadroom-debit)
	}
	if score.WeeklyHeadroom > 0.01 {
		// Keeps belowWeeklyReserve responsive to our own routing between usage
		// refreshes, same as the headroom debits.
		score.WeeklyHeadroom = math.Max(0.01, score.WeeklyHeadroom-debit)
	}
	score.shortDebit += short - score.ShortHeadroom
	return score
}

// measuredScore is the score from the last usage refresh, with no live debit
// applied, decorated with the per-account facts the scheduler was built with:
// parked and live session counts and the owner's holdout. The debit is our own
// optimism about requests already in flight, not evidence that an account is
// empty, so decisions that evict work rather than merely reorder picks read
// this instead of score().
//
// Counts are keyed by ScoreKey(provider, id) -- the proxy's
// SchedulerSessionCounts keys them that way so one email that is both a Codex
// account and a Claude profile does not share a count -- with the bare ID read
// as a fallback for callers that still key by ID. Reading only one spelling
// silently zeroes the other's counts: no error, the ranking just stops seeing
// sessions.
func (s Scheduler) measuredScore(provider account.Provider, accountID string) Score {
	key := ScoreKey(provider, accountID)
	score, ok := s.scores[key]
	if !ok {
		score = Score{AccountID: accountID, Provider: provider, Headroom: 1, ShortHeadroom: 1}
	}
	score.quotaPool = s.quotaPool
	if s.now != nil {
		score.asOf = s.now()
	}
	if ok && score.Remote {
		// A peer's account, merged into this daemon's ranking (PATCHES §31).
		// Its session counts, live concurrency and holdout are the OWNING
		// daemon's -- published in its verdict and carried on the score -- and
		// this daemon's tables are keyed by its own accounts, so decorating it
		// here would overwrite the peer's live count with a zero and erase the
		// very concurrency the 2026-09-27 incident could not see.
		return score
	}
	score.Budget = s.budgets[key]
	if s.sessionCounts != nil {
		score.Sessions = countFor(s.sessionCounts, key, accountID)
	}
	if s.liveSessionCounts != nil {
		score.LiveSessions = countFor(s.liveSessionCounts, key, accountID)
	}
	score.queueClosed = s.closedAccounts[key]
	score.pinOnly = s.pinOnly[accountID]
	if s.reserves != nil {
		score.Reserve = s.reserveFor(provider, accountID)
		if score.reserveReleased(s.clock()) {
			score.Reserve = 0
		}
	}
	return score
}

// reserveReleased reports whether the owner's holdout is lifted at now
// (PATCHES §60): the account's week rolls within a day. The roll refills the week
// and wipes a holdout kept through it, so for that day the account is unreserved
// everywhere the reserve is read. A reading carried past the roll describes a week
// that is gone, and stays released like inHoldout fails open on it; an unknown
// roll (zero) keeps the reserve.
func (s Score) reserveReleased(now time.Time) bool {
	roll := s.WeeklyResetAt
	if !s.accountWeeklyResetAt.IsZero() {
		roll = s.accountWeeklyResetAt
	}
	return !roll.IsZero() && roll.Sub(now) <= claudeFinalDay
}

// UsableForNewSession is the router's own eligibility answer for a single
// score. Exported so callers stop keeping their own copy: cmd/subrouter and
// internal/proxy each carried a private `Headroom >= 0.40 && ShortHeadroom >=
// 0.40`, which meant the CLI's "usable" column, the status label, and the
// account the proxy marked Active all disagreed with where traffic actually
// went. One predicate, one answer.
func (s Score) UsableForNewSession() bool {
	return s.usableForNewSession()
}

func (s Score) usableForNewSession() bool {
	if s.exhausted() || s.ShortHeadroom < MinShortHeadroomFloor {
		return false
	}
	if s.belowWeeklyReserve() {
		return false
	}
	return s.shortBurnSustainable()
}

// shortBurnSustainable is usableForNewSession's rate clause on its own: false
// when the burn already observed in the 5h window, carried to its reset, would
// spend more than the window has left.
func (s Score) shortBurnSustainable() bool {
	// Weekly-only accounts are gated by exhaustion alone, checked by the
	// caller.
	//
	// A Codex weekly window is a TUMBLING window: it starts on first use and
	// then counts down to zero at 1s/s whether or not anyone spends (measured
	// on a live account reading used=0 while its reset fell 577390 -> 574981
	// over 37 minutes). So budget on an opened account does not keep -- it
	// expires at the roll. Applying a flat headroom floor here, as the fallback
	// below used to, refused every account still holding 39% of
	// its week and forfeited that budget outright: the exact stranding
	// usableForNewSession's own comment claims to have removed, reintroduced for
	// Codex because scoreFromLimitWindows aliases ShortHeadroom to the weekly
	// level while dropping the timing that would have made the rate reachable.
	//
	// No burn rate here either: the rate gate exists to stop a session
	// starting on a window that will not survive it, which is a question about
	// a 5h bucket refilling shortly. Over seven days it just re-refuses the
	// same budget more slowly.
	if s.WeeklyOnly {
		return true
	}
	// Without window timing there is no rate to compute. Admit the account on
	// the exhaustion floor the caller checked rather than inventing a level:
	// a flat threshold here was refusing accounts holding a third of their
	// window purely because the daemon could not see how much of that window
	// was left, which is a gap in OUR bookkeeping and not a property of the
	// account. The upstream's own 429 is the backstop if the guess is wrong.
	if s.ShortWindowSeconds <= 0 || s.ShortResetAfterSeconds <= 0 {
		return true
	}
	elapsed := float64(s.ShortWindowSeconds - s.ShortResetAfterSeconds)
	// Damp the start of the window. Ten percent spent in the first five
	// minutes is an ordinary session warming up, but extrapolated off five
	// minutes of evidence it projects to twenty times the window and would
	// refuse every account in the fleet. Pretending at least a fifth of the
	// window has run keeps early bursts from being read as trends.
	if floor := float64(s.ShortWindowSeconds) * shortBurnMinElapsedFraction; elapsed < floor {
		elapsed = floor
	}
	consumed := 1 - s.ShortHeadroom
	if consumed <= 0 {
		return true
	}
	// Project the observed burn across the rest of the window. If it would
	// spend more than what is left, something already in flight is ripping
	// through this account -- a monster session, a fleet pointed at it -- and
	// adding another just races both into the wall. Refused however good its
	// weekly numbers look, because the weekly window is not what it is about
	// to run out of.
	projected := (consumed / elapsed) * float64(s.ShortResetAfterSeconds)
	return projected <= s.ShortHeadroom*ShortBurnTolerance
}

// routableForNewSession is whether the account can take one more session: a peer's
// by its own verdict, one of this daemon's own when it passes the gate and has any
// budget. A crowded account can still take one. It ranks last.
func (s Score) routableForNewSession(now time.Time) bool {
	if verdict, ok := s.peerVerdict(); ok {
		return verdict.Eligible
	}
	offer, _ := s.offer(now)
	return s.gate() == "" && offer.Standing < budget.Spent
}

func (s Score) weeklyResetSecondsLeft(now time.Time) float64 {
	if s.WeeklyResetAt.IsZero() {
		return 0
	}
	return s.WeeklyResetAt.Sub(now).Seconds()
}

// belowWeeklyReserve reports whether spending this account would eat into the
// holdout kept back for its owner.
//
// Fails OPEN when the weekly budget is unknown: a zero WeeklyHeadroom on a
// non-exhausted score means "no weekly window was measured", not "the week is
// gone" -- a genuinely spent week drives Headroom to zero and exhausted()
// catches it first. Refusing traffic on missing bookkeeping would turn a
// telemetry gap into an outage, which is the wrong direction for a mechanism
// whose whole job is keeping a way back in.
func (s Score) belowWeeklyReserve() bool {
	if s.Reserve <= 0 || s.WeeklyHeadroom <= 0 {
		return false
	}
	return s.WeeklyHeadroom <= s.Reserve
}

// peerVerdict is the published verdict a Remote score carries, when it carries
// one: a peer that nobody has read yet has none. A local score never consults it.
func (s Score) peerVerdict() (NewSessionVerdict, bool) {
	if !s.Remote || s.PeerVerdict == nil {
		return NewSessionVerdict{}, false
	}
	return *s.PeerVerdict, true
}

func (s Score) evicted() bool {
	return s.exhausted() && !s.awaitsReset() || s.inHoldout()
}

// awaitsReset reports an account whose week reads as spent, that nobody was refused
// on yet (a refusal takes the short headroom too), and whose reset is used at the
// first refusal. Its sessions stay for that. The owner, 2026-12-23: "It shouldn't
// switch immediately if it was going to do a reset."
func (s Score) awaitsReset() bool {
	return s.ShortHeadroom > 0 && s.Budget != nil && s.Budget.ResetNext && s.Budget.Meters[0].Left == 0
}

// inHoldout is the hard holdout: the MEASURED weekly remainder has reached the
// owner's reserve. belowWeeklyReserve stays the soft new-session gate; it reads
// WeeklyHeadroom, which is reduced by live debits: conservative for starting a
// session, wrong for evicting one.
func (s Score) inHoldout() bool {
	if s.Reserve <= 0 || s.WeeklyRemaining <= 0 {
		return false
	}
	// A reading from before the week rolled is carried forward when a usage
	// fetch fails. Its remainder describes a week that no longer exists, and
	// as a HARD limit it would evict sessions from an account that just got a
	// fresh week. Stale fails open, like unmeasured.
	now := s.asOf
	if now.IsZero() {
		now = time.Now()
	}
	if !s.WeeklyResetAt.IsZero() && !now.Before(s.WeeklyResetAt) {
		return false
	}
	return s.WeeklyRemaining <= s.Reserve
}

func (s Score) exhausted() bool {
	return s.Headroom <= 0 || s.ShortHeadroom <= 0
}

// ExhaustionClearsAt reports when the measured windows stop holding this
// score exhausted (upstream #530). A score that is not exhausted returns
// (zero, true). An exhausted score returns its windows' latest reset, or false
// when any exhausting window's reset is unknown (including scores with no
// window evidence at all, such as a synthetic zero for a missing model pool).
// It reads exhausted(), not evicted(): an owner's holdout is not a window that
// resets.
func (s Score) ExhaustionClearsAt() (time.Time, bool) {
	if !s.exhausted() {
		return time.Time{}, true
	}
	if s.ExhaustedResetUnknown || s.ExhaustedResetAt.IsZero() {
		return time.Time{}, false
	}
	return s.ExhaustedResetAt, true
}
