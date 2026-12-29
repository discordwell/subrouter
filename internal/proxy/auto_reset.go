package proxy

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/models"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// The daemon claims an account's next saved reset by itself when the account
// runs out (PATCHES §93), or when the reset is about to expire (§142,
// auto_reset_expiry.go). This file is §93.1: the mode, the two moments a
// claim is considered, the owner's under-1-percent condition, which reset,
// the one decision, and shadow mode, which logs what real mode would claim.
// Real mode's claim, in place and never twice, is §93.2 (auto_reset_claim.go).
//
// Only the daemon that holds an account's credential decides for it. The wall
// is seen on this daemon's own upstream answers, and a reading is one of this
// daemon's own usage rows; a peer's body is never one.

// AutoResetMode is what claim_resets says.
type AutoResetMode int

const (
	// AutoResetOff decides nothing. It is the zero value, so a Server that
	// was never configured (every test that does not ask) behaves as before
	// §93; serve sets the mode from the environment, shadow when unset.
	AutoResetOff AutoResetMode = iota
	// AutoResetShadow decides and logs what real mode would claim, and
	// claims nothing.
	AutoResetShadow
	// AutoResetReal claims (§93.2).
	AutoResetReal
)

func (m AutoResetMode) String() string {
	switch m {
	case AutoResetShadow:
		return "shadow"
	case AutoResetReal:
		return "real"
	}
	return "off"
}

// Ruling 2026-11-23: an automatic claim happens only while the account has
// under 1% left on the meter the reset gives back -- the week for a full
// Claude reset or a Codex credit, the Fable meter for a Fable reset. The
// owner keeps this condition on until they turn it off themselves, "once we're
// more confident" (serve passes it, setRules). Since their
// ruling of 2026-12-21 a reset about to expire does not need it
// (autoResetBeforeExpiry).
const autoResetNearEmptyLeft = 0.01

const (
	// autoResetReadingMaxAge is the oldest reading the condition goes by, but
	// for a spent meter (stillSpent), and how often a spent account is looked at
	// again without a new one.
	autoResetReadingMaxAge = 5 * time.Minute
	// autoResetReadingUsed is how used a meter must read for a reading to be
	// a moment: 99.5 percent.
	autoResetReadingUsed = 99.5
	// autoResetLineEvery is the shortest gap between two would-claim lines for
	// one account and kind.
	autoResetLineEvery = 10 * time.Minute
	// autoResetCreditListEvery is how long a Codex credit list read for a
	// decision is reused.
	autoResetCreditListEvery = 10 * time.Minute
	// autoResetConsiderTimeout bounds one decision at the wall: a Codex
	// decision may read the credit list once.
	autoResetConsiderTimeout = accounts.UsagePageTimeout + 5*time.Second
	// codexFiveHourWindow: a Codex usage limit whose reset is further away
	// than this cannot be the five-hour window, so it is the week's.
	codexFiveHourWindow = 5 * time.Hour
)

const autoResetWouldClaimMessage = "auto reset: would claim the next saved reset"

type autoResetSetting struct {
	mode      AutoResetMode
	nearEmpty bool
}

var autoResetConfig atomic.Pointer[autoResetSetting]

// SetAutoReset sets the mode and the owner's under-1-percent condition for
// the process.
func SetAutoReset(mode AutoResetMode, nearEmpty bool) {
	autoResetConfig.Store(&autoResetSetting{mode: mode, nearEmpty: nearEmpty})
}

// AutoReset reports the mode and whether the under-1-percent condition is on.
// Never set, it is off with the condition on.
func AutoReset() (AutoResetMode, bool) {
	setting := autoResetConfig.Load()
	if setting == nil {
		return AutoResetOff, true
	}
	return setting.mode, setting.nearEmpty
}

// autoResetOn reports a mode other than off: only then is a wall looked for.
func autoResetOn() bool {
	mode, _ := AutoReset()
	return mode != AutoResetOff
}

// autoResetWorthOn is the rule of PATCHES §94.2: on, a claim
// is made only when §94's rule finds it worth making; off, §93.1's rule
// decides alone. Never set, it is off, so a Server that serve did not set up
// decides as §93 did; serve sets it on unless the switch says 0.
var autoResetWorthOn atomic.Bool

// SetAutoResetWorth turns §94.2's rule on or off for the process.
func SetAutoResetWorth(on bool) { autoResetWorthOn.Store(on) }

// AutoResetWorth reports whether §94.2's rule decides.
func AutoResetWorth() bool { return autoResetWorthOn.Load() }

// autoResetMoment is when a claim is considered: at the wall, on a reading, or
// before the reset expires (autoResetBeforeExpiry).
type autoResetMoment string

const (
	autoResetAtTheWall  autoResetMoment = "wall"
	autoResetOnAReading autoResetMoment = "reading"
)

// autoResetMeter is a meter a saved reset gives back.
type autoResetMeter string

const (
	autoResetWeek  autoResetMeter = "week"
	autoResetFable autoResetMeter = "fable"
)

func (m autoResetMeter) words() string {
	if m == autoResetFable {
		return "the Fable meter"
	}
	return "the week"
}

// autoResetKind is what the next reset gives back.
type autoResetKind string

const (
	autoResetKindWeek        autoResetKind = "week"
	autoResetKindFable       autoResetKind = "fable"
	autoResetKindCodexCredit autoResetKind = "codex_credit"
	// autoResetKindUnknown is never claimed automatically.
	autoResetKindUnknown autoResetKind = "unknown"
)

// meter is the meter the owner's condition judges for a reset of this kind.
func (k autoResetKind) meter() autoResetMeter {
	if k == autoResetKindFable {
		return autoResetFable
	}
	return autoResetWeek
}

// tableKind is the kinds table's name for k (accounts.ResetKindNamed).
func (k autoResetKind) tableKind() accounts.ResetKind {
	switch k {
	case autoResetKindWeek:
		return accounts.ResetKindClaudeWeek
	case autoResetKindFable:
		return accounts.ResetKindClaudeFable
	case autoResetKindCodexCredit:
		return accounts.ResetKindCodexRateLimits
	}
	return accounts.ResetKindUnknown
}

// restartsClock is whether a claim of k starts a new seven days, from the
// kinds table.
func (k autoResetKind) restartsClock() accounts.ClockRestart {
	provider := accounts.ProviderClaude
	if k == autoResetKindCodexCredit {
		provider = accounts.ProviderCodex
	}
	spec, _ := accounts.ResetKindNamed(provider, k.tableKind())
	return spec.RestartsClock
}

func (k autoResetKind) words() string {
	switch k {
	case autoResetKindWeek:
		return "a week reset"
	case autoResetKindFable:
		return "a Fable reset"
	case autoResetKindCodexCredit:
		return "a Codex reset credit"
	}
	return "a reset of a kind this daemon does not know"
}

// AutoResetVerdict is what a decision came to.
type AutoResetVerdict string

const (
	AutoResetWouldClaim AutoResetVerdict = "would_claim"
	// AutoResetRefusedByCondition is every other check passed and the owner's
	// under-1-percent condition failed.
	AutoResetRefusedByCondition AutoResetVerdict = "refused_by_condition"
	AutoResetNoClaim            AutoResetVerdict = "no_claim"
	// AutoResetHeldBack is every check of §93.1 passed and §94.2's rule found
	// a claim not worth making now: the pool does not need the reset, or a
	// claim would add too little before the roll.
	AutoResetHeldBack AutoResetVerdict = "held_back"
	// AutoResetClaimed is a real-mode claim the provider says used the reset
	// (§93.2); AutoResetMayHaveLanded one whose answer leaves that unknown,
	// which only a reading settles; AutoResetFailed any other.
	AutoResetClaimed       AutoResetVerdict = "claimed"
	AutoResetMayHaveLanded AutoResetVerdict = "may_have_landed"
	AutoResetFailed        AutoResetVerdict = "failed"
)

// AutoResetDecision is one decision about claiming an account's next saved
// reset. The daemon keeps the last one per account (LastAutoResetDecision).
type AutoResetDecision struct {
	At       time.Time         `json:"at"`
	Account  string            `json:"account"`
	Label    string            `json:"label,omitempty"`
	Provider accounts.Provider `json:"provider"`
	Mode     string            `json:"mode"`
	Moment   string            `json:"moment"`
	Verdict  AutoResetVerdict  `json:"verdict"`
	Kind     string            `json:"kind,omitempty"`
	// Reset is the grant or credit a claim would spend, and ResetExpiresAt
	// its use-by time.
	Reset          string `json:"reset,omitempty"`
	ResetExpiresAt string `json:"reset_expires_at,omitempty"`
	// Left is how much is left on the meter the reset gives back, in words:
	// "0.4%", or why it is not known.
	Left   string `json:"left,omitempty"`
	Reason string `json:"reason"`
	// Turn is what the request at the wall got from the daemon, as today.
	Turn string `json:"turn,omitempty"`
	// Rule is what §94.2's rule used, absent when it did not decide: the
	// rule off, a check of §93.1 stopped the claim first, or the reset was
	// about to expire (§142).
	Rule *AutoResetRule `json:"rule,omitempty"`
}

// AutoResetRule is what §94.2's rule read for one decision (PATCHES §94.3).
type AutoResetRule struct {
	// DecidedBy is the step of the rule the decision stopped at.
	DecidedBy AutoResetRuleStep `json:"decided_by"`
	// Need is the pool's need on the meter the reset is claimed on.
	Need ResetNeed `json:"need"`
	// Pressure is the pool's pressure over Window, the window that decided
	// need; null when need is unknown. Trend is the 6-hour pressure trend.
	Pressure Pressure `json:"pressure"`
	Window   string   `json:"window,omitempty"`
	Trend    *float64 `json:"trend"`
	// Value is the share of a week a claim now adds; null when it is not
	// known. HoursToRoll is null when the account's roll was not read.
	Value       *float64 `json:"value"`
	HoursToRoll *float64 `json:"hours_to_roll"`
}

// AutoResetRuleStep is where §94.2's rule decided, in its order.
type AutoResetRuleStep string

const (
	// AutoResetByUnknownClock is a kind whose restarts_clock is unknown:
	// never claimed.
	AutoResetByUnknownClock AutoResetRuleStep = "unknown_clock"
	// AutoResetByRollUnread is no claim: what a claim adds, and whether the
	// roll is a day away (§103), are not known.
	AutoResetByRollUnread AutoResetRuleStep = "roll_unread"
	// AutoResetByRollGate is held back: the meter the reset gives back rolls
	// in under 24 hours, and it is not the reset's last chance (§103).
	AutoResetByRollGate AutoResetRuleStep = "roll_gate"
	// AutoResetByExpiryWindow and AutoResetByLastChance claim at any value.
	AutoResetByExpiryWindow AutoResetRuleStep = "expiry_window"
	AutoResetByLastChance   AutoResetRuleStep = "last_chance"
	// AutoResetByNeed is the pool's need: held back when it is no, no claim
	// when it is unknown.
	AutoResetByNeed AutoResetRuleStep = "need"
	// AutoResetByOneAtATime is held back: no session is on the account, and
	// another one goes first (§157).
	AutoResetByOneAtATime AutoResetRuleStep = "one_at_a_time"
	// AutoResetByValue is what a claim adds: held back under the floor,
	// claimed at or above it.
	AutoResetByValue AutoResetRuleStep = "value"
)

// autoResetNext is the provider's next reset: the one a claim would spend.
type autoResetNext struct {
	kind      autoResetKind
	id        string
	expiresAt string
	// left is how many uses its provider lists for it, 0 when that is not known.
	left int
	// what names an unknown kind: what it clears, or its type.
	what string
	// none says why no reset can be claimed now; "" when one can.
	none string
	// belowLimit is a reset that needs a limit, on an account that was at none when its
	// resets were last read (claudeGrantWaitsOnlyForALimit).
	belowLimit bool
}

// autoResetReading is one meter as a usage reading measured it.
type autoResetReading struct {
	left float64 // fraction left, 0 to 1
	at   time.Time
	// roll is when the meter's window rolls, as the reading gave it; zero
	// when it gave none.
	roll time.Time
	// length is how long that window is, zero when the reading gave none. A
	// Codex plan can meter 30 days where the others meter a week.
	length time.Duration
}

// stillSpent reports a meter that had nothing left when it was read, however long ago,
// and has not rolled since. Nobody reads such an account again before its roll, and a
// claim that goes by its reading reads it live first.
func (r autoResetReading) stillSpent(now time.Time) bool {
	return r.left < autoResetNearEmptyLeft && r.roll.After(now)
}

// autoResetFacts is everything one decision reads.
type autoResetFacts struct {
	moment autoResetMoment
	// wallMeter is the meter the refusal at the wall named, "" when it named
	// none a reset gives back (its readings decide then).
	wallMeter autoResetMeter
	// readingMeter is the meter a reading moment found at its limit.
	readingMeter   autoResetMeter
	deadCredential string
	// demand is a request at the wall or a warm session on the account.
	// poolAsks lets the pool's need stand for one (§157), which §94.2's facts
	// decide.
	demand    bool
	poolAsks  bool
	next      autoResetNext
	readings  map[autoResetMeter]autoResetReading
	nearEmpty bool
	now       time.Time
	// worth is what §94.2's rule reads; nil decides by §93.1's rule alone
	// (AutoResetWorth).
	worth *autoResetWorth
}

// spentSince is when a request or a reading found the account at its limit, zero for a claim that needs none. A page that
// was asked for before then does not show it.
func (f autoResetFacts) spentSince() time.Time {
	switch f.moment {
	case autoResetAtTheWall:
		return f.now
	case autoResetOnAReading:
		return f.readings[f.readingMeter].at
	}
	return time.Time{}
}

// autoResetWorth is what §94.2's rule reads about a claim of the next reset.
type autoResetWorth struct {
	// label names the meter the reset is claimed on: Claude week, Claude
	// Fable, Codex week.
	label string
	// need is the pool's need on that meter, with its pressures.
	need MeterNeed
	// own is the account's own figures on that meter.
	own UsageMeterBurn
	// restarts is the kind's restarts_clock in the kinds table.
	restarts accounts.ClockRestart
	// roll is when the account's window on that meter rolls; zero when not
	// read.
	roll time.Time
	// expires is when the reset expires; zero when it has no date.
	expires time.Time
	// window is the kind and date's expiry window (§94.1); nil without one.
	window *accounts.ResetExpiryWindow
	// next is whether the reset is used as soon as the meter is spent
	// (budget.Choose).
	next bool
	// idle is an account with no demand of its own (§157), and ahead why another
	// account of the pool goes before this one, "" when none does (claimAtLimit).
	idle  bool
	ahead string
}

// resetValueFloor is the least share of a week a claim must add, outside
// the expiry window and last chance: a claim worth less is held back.
const resetValueFloor = 0.25

// decideAutoReset is the one decision (PATCHES §93.1, §94.2), for an account
// this daemon holds (only such an account ever has a moment): claim when a
// moment has come, its credential is alive, there is demand on it or the pool
// may ask for it (§157), its next reset is one this daemon knows and can claim
// now, and -- while the owner's condition is on -- the meter that reset gives
// back has under 1% left. With §94.2's facts it then claims only when the claim
// is worth making (decideWorth). It returns the verdict with its reason; the
// caller fills in who, when and the turn.
func decideAutoReset(f autoResetFacts) AutoResetDecision {
	d := AutoResetDecision{Moment: string(f.moment), Verdict: AutoResetNoClaim}
	switch {
	case f.deadCredential != "":
		d.Reason = "its credential is dead: " + f.deadCredential
		return d
	case !f.demand && !f.poolAsks:
		d.Reason = "no demand: no request met the wall and no warm session is on the account"
		return d
	case f.next.none != "":
		d.Reason = f.next.none
		return d
	}
	d.Kind, d.Reset, d.ResetExpiresAt = string(f.next.kind), f.next.id, f.next.expiresAt
	if f.next.kind == autoResetKindUnknown {
		d.Reason = "the next reset is of a kind this daemon does not know (" + f.next.what + "); such a reset is never claimed automatically"
		return d
	}
	if f.moment == autoResetBeforeExpiry {
		return decideBeforeExpiry(f, d)
	}
	meter := f.next.kind.meter()
	left, known, why := autoResetMeterLeft(f, meter)
	d.Left = why
	if known {
		d.Left = fmt.Sprintf("%.1f%%", left*100)
	}
	moment := autoResetMomentWords(f)
	next := "the next reset is " + f.next.kind.words() + ", which gives back " + meter.words()
	if f.nearEmpty && (!known || left >= autoResetNearEmptyLeft) {
		d.Verdict = AutoResetRefusedByCondition
		if known {
			why = fmt.Sprintf("%s has %.1f%% left", meter.words(), left*100)
		}
		d.Reason = moment + "; " + next + "; refused by the under-1-percent condition: " + why
		return d
	}
	d.Verdict = AutoResetWouldClaim
	d.Reason = moment + "; " + next
	if f.worth != nil {
		d.Verdict, d.Reason, d.Rule = decideWorth(*f.worth, meter, f.now, d.Reason)
	}
	return d
}

// rate is the rate w's claim is valued at (claimRateOf).
func (w autoResetWorth) rate() claimRate {
	pool, _ := longestPressure(w.need.Pressure)
	return claimRateOf(w.own, pool)
}

// hold is §103's gate on claiming w's reset, which gives back meter, at now.
func (w autoResetWorth) hold(meter autoResetMeter, now time.Time) resetHold {
	return resetHoldOf(meter, w.roll.Sub(now), !w.roll.IsZero(), lastChance(w.next, w.expires, w.roll))
}

// decideWorth is §94.2's rule, once every check of §93.1 has passed. A reset
// whose clock nobody knows is never claimed. §103's gate comes next: no claim
// while the roll of meter, the one the reset gives back, is unread or under
// 24 hours away, unless it is the reset's last chance. The account's week does
// not enter it, for a Fable reset too (§105). Inside its expiry window, or
// in its last chance, a reset is claimed at any value. Otherwise it is claimed
// only when the pool needs its saved resets on the meter and a claim adds at
// least resetValueFloor of a week before the roll. For an idle account the pool
// must need them whatever the date. No other account may go first (ahead), for an idle
// one until the day before the roll: a claim that keeps the roll needs a day to spend a
// week (§157). It returns the verdict, its reason, and what the rule used (§94.3).
func decideWorth(w autoResetWorth, meter autoResetMeter, now time.Time, reason string) (AutoResetVerdict, string, *AutoResetRule) {
	rate := w.rate()
	value := claimValueOf(w.restarts, w.roll.Sub(now), rate)
	used := AutoResetRule{Need: w.need.Answer, Window: w.need.Window, Pressure: w.need.Pressure[w.need.Window], Trend: w.need.Trend}
	if !w.roll.IsZero() {
		hours := math.Round(max(w.roll.Sub(now), 0).Hours()*10) / 10
		used.HoursToRoll = &hours
		if value.known {
			used.Value = &value.value
		}
	}
	by := func(step AutoResetRuleStep) *AutoResetRule {
		rule := used
		rule.DecidedBy = step
		return &rule
	}
	if _, known := w.restarts.Restarts(); !known {
		return AutoResetNoClaim, reason + "; " + value.why + "; such a reset is never claimed automatically", by(AutoResetByUnknownClock)
	}
	switch hold := w.hold(meter, now); hold.verdict {
	case AutoResetHeldBack:
		return hold.verdict, reason + "; held back: " + hold.why, by(hold.by)
	case AutoResetNoClaim:
		return hold.verdict, reason + "; " + hold.why + ", so nothing is claimed", by(hold.by)
	}
	// With the roll first, an account that was emptied for its reset has only until
	// then, also when its last session is gone.
	asked := !w.idle || w.need.Answer == ResetNeedYes || w.next && w.roll.Before(w.expires)
	if w.idle && w.need.Answer == ResetNeedYes {
		reason += fmt.Sprintf("; no session is on the account, and the pool needs its saved resets on the %s (%s)", w.label, w.need.Why)
	}
	if w.ahead != "" && !(w.idle && w.roll.Sub(now) < ResetRollWaste) {
		return AutoResetHeldBack, reason + "; held back: empty accounts are claimed one at a time, and " + w.ahead, by(AutoResetByOneAtATime)
	}
	// Before the window, so that a claim the gate let through on its last chance
	// says so.
	if asked && lastChance(w.next, w.expires, w.roll) {
		return AutoResetWouldClaim, reason + "; " + lastChanceWords(meter, w.expires, w.roll), by(AutoResetByLastChance)
	}
	if asked && w.window != nil && !now.Before(w.window.OpensAt) {
		return AutoResetWouldClaim, fmt.Sprintf("%s; inside its expiry window, open since %s, %s before the reset expires: any demand at the limit is enough",
			reason, w.window.OpensAt.UTC().Format(time.RFC3339), shortDuration(time.Duration(w.window.LeadSeconds)*time.Second)), by(AutoResetByExpiryWindow)
	}
	if w.need.Answer == ResetNeedNo {
		return AutoResetHeldBack, fmt.Sprintf("%s; held back: the pool does not need its saved resets on the %s (%s), so the rest of the pool can carry the work",
			reason, w.label, w.need.Why), by(AutoResetByNeed)
	}
	if w.need.Answer != ResetNeedYes {
		return AutoResetNoClaim, fmt.Sprintf("%s; the pool's burn on the %s is not known yet (%s), so nothing is claimed", reason, w.label, w.need.Why),
			by(AutoResetByNeed)
	}
	if value.value < resetValueFloor {
		return AutoResetHeldBack, fmt.Sprintf("%s; held back: the roll is %s away, and a claim would add %.2f of a week, under the floor of %.2f (%s)",
			reason, shortDuration(max(w.roll.Sub(now), 0)), value.value, resetValueFloor, value.why), by(AutoResetByValue)
	}
	return AutoResetWouldClaim, fmt.Sprintf("%s; the pool needs its saved resets on the %s (%s), and a claim adds %.2f of a week (%s)",
		reason, w.label, w.need.Why, value.value, value.why), by(AutoResetByValue)
}

// holdBeforeSend is §103's gate again on a real claim just before it sends,
// on live, the meters of the read the claim goes by, at now: the decision's
// roll, replaced by live's when live read it after the decision's reading. So
// a roll that came under 24 hours between the decision and the send holds the
// claim; a week that ran low does not (§105). With §94's rule off (no worth)
// there is no gate.
func (f autoResetFacts) holdBeforeSend(live map[autoResetMeter]autoResetReading, now time.Time) error {
	if f.worth == nil {
		return nil
	}
	meter := f.next.kind.meter()
	w := *f.worth
	if reading, ok := live[meter]; ok && reading.at.After(f.readings[meter].at) && !reading.roll.IsZero() {
		w.roll = reading.roll
	}
	if hold := w.hold(meter, now); hold.by != "" {
		return fmt.Errorf("§103 holds it on the reading before the claim: %s", hold.why)
	}
	return nil
}

// autoResetMeterLeft is how much meter has left: nothing, when the wall's
// own refusal was on it; else what a reading no older than five minutes
// measured. known is false otherwise, and why says so.
func autoResetMeterLeft(f autoResetFacts, meter autoResetMeter) (left float64, known bool, why string) {
	if f.moment == autoResetAtTheWall && f.wallMeter == meter {
		return 0, true, ""
	}
	reading, ok := f.readings[meter]
	if !ok {
		return 0, false, meter.words() + " is unread"
	}
	if age := f.now.Sub(reading.at); age > autoResetReadingMaxAge && !(f.moment == autoResetOnAReading && reading.stillSpent(f.now)) {
		return reading.left, false, fmt.Sprintf("%s was last read %s ago", meter.words(), age.Round(time.Minute))
	}
	return reading.left, true, ""
}

func autoResetMomentWords(f autoResetFacts) string {
	if f.moment == autoResetOnAReading {
		reading := f.readings[f.readingMeter]
		return fmt.Sprintf("a reading says %s is %.1f%% used", f.readingMeter.words(), (1-reading.left)*100)
	}
	if f.wallMeter == "" {
		return "a request met a usage limit that names no meter"
	}
	return "a request met the limit of " + f.wallMeter.words()
}

// autoResets is the daemon's memory of its decisions, shared by every Server
// copy over one AccountRef (sharedAutoResets).
type autoResets struct {
	// deciding is held from the look at what the pool has left until the claim that this
	// decides on has started (claimAtLimit). It is taken before mu.
	deciding sync.Mutex
	mu       sync.Mutex
	// now is the clock; a test sets it.
	now func() time.Time
	// last is each account's last decision, by ScoreKey.
	last map[string]AutoResetDecision
	// lines is when the last would-claim line was logged, by ScoreKey and kind,
	// and which not-claimed lines were (warnNotClaimed).
	lines map[string]time.Time
	// readings is the newest reading already considered, by ScoreKey, and looked
	// when that was.
	readings, looked map[string]time.Time
	// credits are the Codex credit lists a decision read, by ScoreKey.
	credits map[string]autoResetCreditList
	// running is the automatic claim in flight on an account, by ScoreKey,
	// and latches each account's last one until a reading settles it
	// (§93.2, auto_reset_claim.go).
	running map[string]*autoResetClaim
	latches map[string]autoResetLatch
	// waits are the accounts of which a claim waits for a page (claimWaits).
	waits map[string]*claimWait
}

type autoResetCreditList struct {
	credit accounts.RateLimitResetCredit
	found  bool
	at     time.Time
	err    error // of a list that ran out of its time
}

func newAutoResets() *autoResets {
	return &autoResets{now: time.Now, last: map[string]AutoResetDecision{}, lines: map[string]time.Time{},
		readings: map[string]time.Time{}, looked: map[string]time.Time{}, credits: map[string]autoResetCreditList{},
		running: map[string]*autoResetClaim{}, latches: map[string]autoResetLatch{}, waits: map[string]*claimWait{}}
}

func (r *AccountRef) sharedAutoResets() *autoResets {
	if r == nil {
		return newAutoResets()
	}
	if memory := r.autoResetMemory.Load(); memory != nil {
		return memory
	}
	r.autoResetMemory.CompareAndSwap(nil, newAutoResets())
	return r.autoResetMemory.Load()
}

func (m *autoResets) clock() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.now()
}

// record keeps d as the account's last decision and reports whether it gets
// a would-claim line: at most one per account and kind in autoResetLineEvery.
func (m *autoResets) record(key string, d AutoResetDecision) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last[key] = d
	if d.Verdict != AutoResetWouldClaim {
		return false
	}
	lineKey := key + "\x00" + d.Kind
	if last, ok := m.lines[lineKey]; ok && d.At.Sub(last) < autoResetLineEvery {
		return false
	}
	m.lines[lineKey] = d.At
	return true
}

// looksNow reports whether the spent account key is due for a look at its reading
// measured at, and remembers it: when that is newer than the last one considered, or
// autoResetReadingMaxAge after the last look, since what the pool needs changes without
// a reading of this account.
func (m *autoResets) looksNow(key string, at time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if !at.After(m.readings[key]) && now.Sub(m.looked[key]) < autoResetReadingMaxAge {
		return false
	}
	m.readings[key], m.looked[key] = at, now
	return true
}

// LastAutoResetDecision is the last decision this daemon made for one of its
// own accounts.
func (s Server) LastAutoResetDecision(provider accounts.Provider, id string) (AutoResetDecision, bool) {
	memory := s.AccountRef.sharedAutoResets()
	memory.mu.Lock()
	defer memory.mu.Unlock()
	d, ok := memory.last[selectacct.ScoreKey(schedulerAccountProvider(provider), id)]
	return d, ok
}

// autoResetWall is one refusal at a wall: the account it was on, and the
// meter it named ("" for none). decided is a wall the retry transport
// already decided for while the turn waited on it (§93.2).
type autoResetWall struct {
	account accounts.Account
	meter   autoResetMeter
	decided bool
}

// claudeAutoResetWallMeter reads a Claude answer: a 429 that rejects the week
// (7d) is the week's wall, one that rejects the Fable bucket (7d_oi) the
// Fable meter's. A 429 that rejects only the five-hour window is no wall: no
// saved reset is claimed for it. A rejection that names no window is a wall
// whose meter the readings decide.
func claudeAutoResetWallMeter(status int, header http.Header) (autoResetMeter, bool) {
	if status != http.StatusTooManyRequests {
		return "", false
	}
	fable, _ := models.Of(models.Fable)
	switch {
	case claudeResponseCooksWeeklyWindow(header):
		return autoResetWeek, true
	case claudeWindowRejected(header, fable.Header):
		return autoResetFable, true
	case claudeWindowRejected(header, "5h"):
		return "", false
	case claudeUnifiedStatus(header) == "rejected":
		return "", true
	}
	return "", false
}

// codexAutoResetWallMeter reads a Codex usage-limit refusal. A workspace
// refusal (a spend cap, credits depleted) is no wall: no reset credit lifts
// it. A refusal whose own reset is more than five hours away is the week's;
// any other names no meter, and the readings decide.
func codexAutoResetWallMeter(body []byte, now time.Time) (autoResetMeter, bool) {
	until, workspace, ok := codexUsageLimitHold(body, now)
	switch {
	case !ok:
		return "", usageLimitJSON(body)
	case workspace:
		return "", false
	case until.Sub(now) > codexFiveHourWindow:
		return autoResetWeek, true
	}
	return "", true
}

// autoResetWallOf reads response as a wall on account, or reports none.
// Only a Claude or Codex OAuth account can be at one; the body of a Codex
// answer is peeked, never consumed.
func autoResetWallOf(account accounts.Account, response *http.Response, now time.Time) (autoResetWall, bool) {
	if response == nil || account.ID == "" {
		return autoResetWall{}, false
	}
	var meter autoResetMeter
	var ok bool
	switch accountProviderOrCodex(account) {
	case accounts.ProviderClaude:
		meter, ok = claudeAutoResetWallMeter(response.StatusCode, response.Header)
	case accounts.ProviderCodex:
		meter, ok = codexAutoResetWallMeter(peekResponseBodyPrefix(response), now)
	}
	return autoResetWall{account: account, meter: meter}, ok
}

// autoResetWallsSeenKey marks a response whose walls the retry transport
// already noted, so the passive capture of the same answer does not note
// them again.
type autoResetWallsSeenKey struct{}

func markAutoResetWallsSeen(response *http.Response) *http.Response {
	if response == nil {
		return nil
	}
	request := response.Request
	if request == nil {
		request = &http.Request{}
	}
	response.Request = request.WithContext(context.WithValue(request.Context(), autoResetWallsSeenKey{}, true))
	return response
}

func autoResetWallsSeen(response *http.Response) bool {
	if response == nil || response.Request == nil {
		return false
	}
	seen, _ := response.Request.Context().Value(autoResetWallsSeenKey{}).(bool)
	return seen
}

// autoResetTurnAfterFailover says what the retry transport did with a turn
// that met a wall on walled: the answer it returned, and from which account
// of the same provider, by its label (§87).
func (s Server) autoResetTurnAfterFailover(walled accounts.Account, response *http.Response, err error) string {
	switch {
	case err != nil || response == nil:
		return "failed before an answer"
	case response.StatusCode >= 200 && response.StatusCode < 300:
		routed, ok := routedResponseAccount(response)
		switch {
		case !ok || routed.ID == "":
			return "served by a fallback stage (an API key, Bedrock or the peer)"
		case routed.ID == walled.ID:
			return "served on the same account by another model"
		}
		row := s.autoResetRow(accounts.Account{ID: routed.ID, Provider: walled.Provider})
		return "moved to another account (" + autoResetLabel(row, routed.ID) + ")"
	}
	return fmt.Sprintf("answered %d", response.StatusCode)
}

// autoResetLabel is how the views name an account (§87): its usage row's
// label, else id.
func autoResetLabel(row *AccountUsageStatus, id string) string {
	if row != nil && strings.TrimSpace(row.Label) != "" {
		return row.Label
	}
	return id
}

// Turns at a Codex websocket wall, as the relay answers them.
const (
	autoResetTurnReconnect        = "the socket was closed so the client reconnects onto another account"
	autoResetTurnRefusalDelivered = "answered with the provider's refusal"
)

// autoResetAtTheWall considers a claim for the account a real request just
// met a wall on; its callers look for a wall only when autoResetOn. The
// decision runs in the background, so the turn never waits for it; what the
// turn got (turn) is today's whatever the mode. In real mode a claim it
// decides on runs too (§93.2), and later turns for the account wait on it.
func (s Server) autoResetAtTheWall(wall autoResetWall, turn string) {
	if s.AccountRef == nil || s.CredentialBroker != nil {
		return
	}
	s.AccountRef.startBackground(s.Lifecycle, func() {
		ctx, cancel := context.WithTimeout(context.Background(), autoResetConsiderTimeout)
		defer cancel()
		s.autoResetDecideAtTheWall(ctx, wall, turn)
	})
}

// autoResetDecideAtTheWall decides for wall and acts on the decision. It
// returns the claim that runs on the account, a new one or one already in
// flight (then nothing is decided again), the one on another account that has to
// end first (claimAtLimit), or nil.
func (s Server) autoResetDecideAtTheWall(ctx context.Context, wall autoResetWall, turn string) *autoResetClaim {
	account, own := s.autoResetOwnAccount(accountProviderOrCodex(wall.account), wall.account.ID)
	// A pin-only account's resets are claimed by hand only (§98), and a tenant's are the tenant's, whatever the operator has
	// chosen for their own.
	if !own || s.tenantControlAuthorized || s.pinOnlyAccount(account.ID) {
		return nil
	}
	if claim := s.autoResetRunningClaim(account); claim != nil {
		return claim
	}
	return s.claimAtLimit(ctx, account, s.autoResetRow(account), autoResetFacts{
		moment: autoResetAtTheWall, wallMeter: wall.meter, demand: true,
	}, turn)
}

// claimAtLimit decides for an account at its limit and acts on the decision. It returns
// the claim that runs on the account, or nil. One claim gives the pool a whole week. So
// what is claimed only because nobody has room (poolSpent) waits for a claim under way on
// another account, and is then decided by what the pool has. When this process makes that
// claim, it is returned. A pool that is short by its burn needs every week at once, so
// nothing waits there.
func (s Server) claimAtLimit(ctx context.Context, account accounts.Account, row *AccountUsageStatus, f autoResetFacts, turn string) *autoResetClaim {
	d, f := s.considerAutoReset(ctx, account, row, f, turn)
	memory := s.AccountRef.sharedAutoResets()
	memory.deciding.Lock()
	defer memory.deciding.Unlock()
	worth := f.worth
	if worth == nil {
		return s.actOnAutoReset(account, f, d)
	}
	// Before the pool is looked at, which shows what a claim gave back once it has ended.
	running, underWay := s.claimUnderWay(account, memory.clock())
	spent := d.Verdict != AutoResetWouldClaim && s.poolSpent(account, f)
	if spent {
		worth.need = needOfASpentPool
	}
	switch {
	case worth.idle && worth.need.Answer == ResetNeedYes:
		worth.ahead = s.goesBefore(account, f.next.kind.meter(), f.now)
	case spent:
		worth.ahead = underWay
	}
	again := decideAutoReset(f)
	d.Verdict, d.Reason, d.Rule = again.Verdict, again.Reason, again.Rule
	claim := s.actOnAutoReset(account, f, d)
	if d.Rule.DecidedBy == AutoResetByOneAtATime {
		return running
	}
	return claim
}

// claimsAtTheWall has the reset used of the account that refused a turn at wall, by the
// rules of every wall (§93.1), while the turn waits, and reports that the turn may go
// again on the same account. A claim on another account, which had to end first, and a
// try below the limit that was still under way are no answer to this wall: it is decided
// anew after one, while a turn waits at all.
func (s Server) claimsAtTheWall(ctx context.Context, wall autoResetWall) bool {
	defer progressOf(ctx).errand()()
	for began := time.Now(); ; {
		consider, cancel := context.WithTimeout(context.WithoutCancel(ctx), autoResetConsiderTimeout)
		claim := s.autoResetDecideAtTheWall(consider, wall, autoResetTurnWaits)
		cancel()
		result, answered := claim.waitFor(ctx, s.Lifecycle)
		if answered && claim.latch.Account == wall.account.ID && (!claim.latch.BelowLimit || result.landed || result.unsure) {
			return result.servesInPlace()
		}
		if !answered || time.Since(began) > autoResetWaitFor(accountProviderOrCodex(wall.account)) {
			return false
		}
	}
}

// RunAutoReset runs a background pass every interval (autoResetPass): each
// new usage reading of this daemon's own accounts is looked at for the
// reading moment. It reads the rows the usage reads already published, so it
// adds no usage fetch.
func (s Server) RunAutoReset(ctx context.Context, every time.Duration) {
	if s.AccountRef == nil || every <= 0 {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.autoResetPass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// resetPeerRefreshAge is how old a peer's last usage body may be before the
// background pass reads it again (part I): the pool that §94's decision reads
// must not be one daemon's accounts alone.
const resetPeerRefreshAge = 5 * time.Minute

// autoResetPass is one background pass of automatic resets: it reads again
// each peer whose body is stale, then looks at each new reading for the
// reading moment (§93.1), then for a reset about to expire (§142), and last
// notes what the pool needs. With the mode off it does nothing.
func (s Server) autoResetPass(ctx context.Context) {
	if mode, _ := AutoReset(); mode == AutoResetOff || s.AccountRef == nil || s.CredentialBroker != nil || ctx.Err() != nil {
		return
	}
	s.refreshStaleResetPeers()
	s.autoResetReadings(ctx)
	s.autoResetExpiring(ctx)
	s.noteResetNeeds()
}

// refreshStaleResetPeers reads again each peer whose last usage body is older
// than resetPeerRefreshAge, or that has none. Only the background pass calls it:
// never a turn at the wall, and never the usage-status handler, so two peers
// cannot set off each other's reads.
func (s Server) refreshStaleResetPeers() {
	deadline := time.Now().Add(peerViewReadWait)
	var wg sync.WaitGroup
	for _, p := range s.peers() {
		if usage := p.cachedUsage(); len(usage.Body) > 0 && time.Since(usage.At) < resetPeerRefreshAge {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.usageForDecision(deadline)
		}()
	}
	wg.Wait()
}

// noteResetNeeds reads the pool, so that its need of its saved resets is remembered
// from one pass to the next (resetNeeds) whether or not anybody asks for a page.
func (s Server) noteResetNeeds() {
	s.resetPoolOf(s.AccountRef.withUsageBurn(s.withHeldResets(s.autoResetRows())), s.AccountRef.sharedAutoResets().clock())
}

// autoResetReadings is one pass over the last readings of this daemon's own
// accounts. One is a moment when it says that a meter which a saved reset gives
// back is at least 99.5% used, is at most five minutes old or not rolled since
// (stillSpent), is due for a look (looksNow), and the account's next reset can be
// claimed now.
func (s Server) autoResetReadings(ctx context.Context) {
	if mode, _ := AutoReset(); mode == AutoResetOff || s.AccountRef == nil || s.CredentialBroker != nil || ctx.Err() != nil {
		return
	}
	memory, rows := s.AccountRef.sharedAutoResets(), s.autoResetRows()
	now := memory.clock()
	for i := range rows {
		row := rows[i]
		provider := accountProviderFor(row.Provider)
		if row.AuthMode != accounts.AuthModeOAuth || (provider != accounts.ProviderClaude && provider != accounts.ProviderCodex) {
			continue
		}
		account, own := s.autoResetOwnAccount(provider, row.ID)
		if !own || !row.UsageFresh || row.UsageMeasuredAt.IsZero() {
			continue
		}
		key := selectacct.ScoreKey(schedulerAccountProvider(provider), account.ID)
		// Any reading may settle an earlier automatic claim (§93.2).
		readings := autoResetReadingsOf(&row)
		last := s.autoResetLatchNow(key, readings)
		meter, spent := autoResetSpentMeter(provider, readings)
		if last.Landed && row.UsageMeasuredAt.Before(last.sentAt()) {
			continue // what it says was given back since
		}
		if !spent || s.pinOnlyAccount(account.ID) || now.Sub(row.UsageMeasuredAt) > autoResetReadingMaxAge && !readings[meter].stillSpent(now) ||
			!memory.looksNow(key, row.UsageMeasuredAt) {
			continue
		}
		if next := s.autoResetNextFor(account, &row, autoResetOnAReading, now); next.none != "" {
			continue
		}
		if s.autoResetRunningClaim(account) != nil {
			continue
		}
		s.claimAtLimit(ctx, account, &row, autoResetFacts{
			moment: autoResetOnAReading, readingMeter: meter, demand: s.autoResetWarmSessionOn(account),
		}, "")
	}
}

// autoResetSpentMeter is the meter a reading found at least 99.5% used: the
// week first, then (Claude) the Fable meter.
func autoResetSpentMeter(provider accounts.Provider, readings map[autoResetMeter]autoResetReading) (autoResetMeter, bool) {
	meters := []autoResetMeter{autoResetWeek}
	if provider == accounts.ProviderClaude {
		meters = append(meters, autoResetFable)
	}
	for _, meter := range meters {
		if reading, ok := readings[meter]; ok && (1-reading.left)*100 >= autoResetReadingUsed {
			return meter, true
		}
	}
	return "", false
}

// considerAutoReset gathers the rest of f and decides; it returns the
// decision, filled in, and the facts it went by. A Codex decision that would
// claim reads the account's credit list once to name the credit a claim
// would spend: the available one that expires soonest.
func (s Server) considerAutoReset(ctx context.Context, account accounts.Account, row *AccountUsageStatus, f autoResetFacts, turn string) (AutoResetDecision, autoResetFacts) {
	mode, nearEmpty := AutoReset()
	memory := s.AccountRef.sharedAutoResets()
	provider := accountProviderOrCodex(account)
	f.now = memory.clock()
	f.nearEmpty = nearEmpty
	f.deadCredential = s.autoResetDeadCredential(account)
	f.readings = autoResetReadingsOf(row)
	f.next = s.autoResetNextFor(account, row, f.moment, f.now)
	atLimit := f.moment != autoResetBeforeExpiry
	f.poolAsks = atLimit && AutoResetWorth()
	d := decideAutoReset(f)
	// A claim before the expiry asks neither for the credit, named by the list
	// as last read, nor for what a claim at the limit is worth (§142).
	if atLimit && d.Verdict == AutoResetWouldClaim && provider == accounts.ProviderCodex {
		f.next = s.autoResetCodexCredit(ctx, memory, account, f.now)
		d = decideAutoReset(f)
	}
	// §94.2's facts are gathered only for a claim §93.1's rule would make.
	if atLimit && d.Verdict == AutoResetWouldClaim && AutoResetWorth() {
		f.worth = s.autoResetWorthFor(account, f)
		d = decideAutoReset(f)
	}
	d.At, d.Account, d.Provider, d.Mode, d.Turn = f.now, account.ID, provider, mode.String(), turn
	d.Label = autoResetLabel(row, cmp.Or(account.Label, account.ID))
	return d, f
}

// autoResetWorthFor is what §94.2's rule reads about claiming f's next reset
// on account: the pool's need on the meter its kind is claimed on, from this
// daemon's last sweep and each counted peer's last usage body; the account's
// own figures and roll on that meter; the reset's expiry; and the expiry
// window of its kind and date.
func (s Server) autoResetWorthFor(account accounts.Account, f autoResetFacts) *autoResetWorth {
	provider := usageHistoryProvider(account)
	spec, _ := accounts.ResetKindNamed(accounts.Provider(provider), f.next.kind.tableKind())
	rows := s.AccountRef.withUsageBurn(s.withHeldResets(s.autoResetRows()))
	var own UsageBurn
	for _, row := range rows {
		if row.ID == account.ID && usageHistoryProvider(accounts.Account{ID: row.ID, Provider: row.Provider}) == provider {
			own = row.Burn
			break
		}
	}
	worth := s.resetPoolOf(rows, f.now).worth(provider, spec, f, own)
	atLimit := account.ID
	if !f.demand {
		atLimit = ""
	}
	worth.next = s.resetsNext(s.ownRows(), atLimit, f.now)[autoResetKey(account)]
	return worth
}

// worth is what §94.2's rule reads about claiming f's next reset, of the kind
// spec, on provider's account with its own burn.
func (p resetPool) worth(provider string, spec accounts.ResetKindSpec, f autoResetFacts, own UsageBurn) *autoResetWorth {
	meter := p.meter(provider, spec.Meter)
	w := &autoResetWorth{label: meter.Label, need: needOf(nil, nil), restarts: spec.RestartsClock, idle: !f.demand,
		own: own[string(spec.Meter)], roll: f.readings[f.next.kind.meter()].roll}
	if meter.Need != nil {
		w.need = *meter.Need
	}
	reset := accounts.HeldReset{Kind: spec.Kind, Count: 1, ExpiresAt: f.next.expiresAt}
	w.expires, _ = reset.Expires()
	if window, ok := p.window(provider, reset); ok {
		w.window = &window
	}
	return w
}

// actOnAutoReset keeps d as the account's last decision and acts on it:
// shadow mode logs a would-claim; real mode starts the claim (§93.2), unless
// the account's last automatic claim is not settled. It returns the claim
// that runs, or nil.
func (s Server) actOnAutoReset(account accounts.Account, f autoResetFacts, d AutoResetDecision) *autoResetClaim {
	if mode, _ := AutoReset(); mode == AutoResetReal && d.Verdict == AutoResetWouldClaim {
		claim, why := s.startAutoResetClaim(account, f, d)
		if claim != nil {
			return claim
		}
		d.Verdict, d.Reason = AutoResetNoClaim, why+"; "+d.Reason
	}
	memory := s.AccountRef.sharedAutoResets()
	if !memory.record(selectacct.ScoreKey(schedulerAccountProvider(d.Provider), d.Account), d) || s.Logger == nil {
		return nil
	}
	s.Logger.Info(autoResetWouldClaimMessage, autoResetLineFields(d)...)
	return nil
}

// autoResetLineFields are a decision's fields for its log line.
func autoResetLineFields(d AutoResetDecision) []any {
	fields := []any{"account", d.Label, "provider", string(d.Provider), "mode", d.Mode, "moment", d.Moment,
		"kind", d.Kind, "reset", d.Reset, "reset_expires_at", d.ResetExpiresAt, "left", d.Left, "reason", d.Reason}
	if d.Turn != "" {
		fields = append(fields, "turn", d.Turn)
	}
	return fields
}

// autoResetOwnAccount is this daemon's own OAuth account id of provider.
func (s Server) autoResetOwnAccount(provider accounts.Provider, id string) (accounts.Account, bool) {
	if id == "" {
		return accounts.Account{}, false
	}
	for _, account := range oauthAccounts(s.accountList()) {
		if account.ID == id && accountProviderOrCodex(account) == provider {
			return account, true
		}
	}
	return accounts.Account{}, false
}

// autoResetRows is the last reading of each of this daemon's own accounts, whoever asked
// for it. The page of the last sweep is not enough: it is renewed when somebody looks at
// it, and a claim drops it. A row is as old as UsageMeasuredAt says.
func (s Server) autoResetRows() []AccountUsageStatus {
	rows := s.AccountRef.lastReadings()
	for i := range rows {
		rows[i].UsageFresh = !rows[i].UsageMeasuredAt.IsZero()
		if counted := s.AccountRef.sharedHeldResets().counted(rows[i].ID); rows[i].Provider == accounts.ProviderCodex && counted != nil {
			rows[i].ComplimentaryReset = counted
		}
	}
	return rows
}

// autoResetRow is account's row of those, or nil.
func (s Server) autoResetRow(account accounts.Account) *AccountUsageStatus {
	rows, provider := s.autoResetRows(), accountProviderOrCodex(account)
	for i := range rows {
		if rows[i].ID == account.ID && accountProviderFor(rows[i].Provider) == provider {
			return &rows[i]
		}
	}
	return nil
}

// autoResetReadingsOf is the meters a saved reset gives back, as row's
// reading measured them: Claude's week (7d) and Fable meter, Codex's week.
func autoResetReadingsOf(row *AccountUsageStatus) map[autoResetMeter]autoResetReading {
	if row == nil || !row.UsageFresh || row.UsageMeasuredAt.IsZero() {
		return map[autoResetMeter]autoResetReading{}
	}
	return autoResetReadingsIn(accountProviderFor(row.Provider), row.Windows, row.UsageMeasuredAt)
}

// autoResetReadingsIn is those meters in windows, a reading measured at. What only a
// claim says of a meter is no reading, and settles or decides no claim.
func autoResetReadingsIn(provider accounts.Provider, windows []accounts.UsageWindow, at time.Time) map[autoResetMeter]autoResetReading {
	out := map[autoResetMeter]autoResetReading{}
	for _, window := range windows {
		meter, ok := autoResetMeterOf(provider, window)
		if !ok || window.FromClaim {
			continue
		}
		left := min(max((100-window.UsedPercent)/100, 0), 1)
		if current, ok := out[meter]; !ok || left < current.left {
			out[meter] = autoResetReading{left: left, at: at, roll: window.ResetTime(at), length: time.Duration(window.LimitWindowSeconds) * time.Second}
		}
	}
	return out
}

// autoResetMeterOf is the meter that window measures, of those a saved reset gives
// back.
func autoResetMeterOf(provider accounts.Provider, window accounts.UsageWindow) (autoResetMeter, bool) {
	family, _ := models.WithWindow(window.Name)
	switch {
	case window.ExtraUsage != nil:
	case provider == accounts.ProviderClaude && window.Name == "7d" && window.Feature == "":
		return autoResetWeek, true
	case provider == accounts.ProviderClaude && family.Name == models.Fable:
		return autoResetFable, true
	case provider == accounts.ProviderCodex && !accounts.IsModelScopedWindow(window) &&
		!accounts.IsSpendWindow(window) && accounts.IsLongQuotaWindow(window):
		return autoResetWeek, true
	}
	return "", false
}

// autoResetDeadCredential says why account's credential is dead, or "".
func (s Server) autoResetDeadCredential(account accounts.Account) string {
	if login, refused := s.refusedLogin(account); refused {
		if login.cause == nil {
			return "the provider refused it"
		}
		return login.cause.Error()
	}
	return ""
}

// autoResetWarmSessionOn reports demand on account between requests: a session
// assigned to it with a turn in flight or in the last 70 minutes, by the session
// store, which outlives a restart. One that a peer holds is on the peer's account:
// what stands here for it is only what the choice took before the turn left
// (PATCHES §171.6).
func (s Server) autoResetWarmSessionOn(account accounts.Account) bool {
	return s.warmSession(accountProviderOrCodex(account), func(chat session.Assignment) bool { return chat.AccountID == account.ID })
}

// warmSession is the same for the chats of provider, on any of its accounts, that is
// holds for.
func (s Server) warmSession(provider accounts.Provider, is func(session.Assignment) bool) bool {
	if s.Sessions == nil {
		return false
	}
	named, active := string(schedulerAccountProvider(provider)), s.AccountRef.sharedActiveSessions()
	for _, assignment := range s.Sessions.All() {
		if string(providerForStoredSession(assignment.AgentType)) != named || !is(assignment) {
			continue
		}
		warm := time.Since(assignment.UpdatedAt) < warmSessionIdleTTL || time.Since(assignment.AnsweredAt) < warmSessionIdleTTL ||
			active.Active(assignment.AgentType, assignment.SessionID)
		if _, elsewhere := s.livesOn(assignment.AgentType, assignment.SessionID); warm && !elsewhere {
			return true
		}
	}
	return false
}

// autoResetNextFor is the provider's next reset on account. Claude: the
// grant Anthropic names next (next_grant_id), from the block this daemon last
// read with the account's login, which is the week reset before any Fable
// reset. Codex: a credit, when the reading says one is available; which one
// is read only for a claim (autoResetCodexCredit); on a row read before the
// account's last landed claim, the reading after it (blockOn). Neither until
// a reading of the block follows that claim. When there is none, expiresAt is
// that of the reset that expires first, so that the expiry moment can say why
// it is not claimed (§160.1).
func (s Server) autoResetNextFor(account accounts.Account, row *AccountUsageStatus, moment autoResetMoment, now time.Time) autoResetNext {
	claim, _ := s.AccountRef.claimedResetFor(accountProviderOrCodex(account), account.ID)
	block, fromClaim := claim.blockOn(row)
	if fromClaim {
		// Nothing claims on a block that is not a reading (§102.1).
		return autoResetNext{none: "the account's saved resets have not been read; its saved resets were last known from the claim at " +
			claim.at.UTC().Format(time.RFC3339) + ", not from a reading", expiresAt: block.ExpiresAt}
	}
	if accountProviderOrCodex(account) == accounts.ProviderCodex {
		if moment == autoResetBeforeExpiry {
			next := s.AccountRef.sharedHeldResets().nextCredit(account.ID, now)
			if again, ok := s.claimAgain(account, now); ok && next.none != "" {
				return again
			}
			return next
		}
		reset := block
		if reset == nil && row != nil {
			reset = row.ComplimentaryReset
		}
		switch {
		case reset == nil || !reset.Known:
			return autoResetNext{none: "the account's reset credits have not been read"}
		case !reset.Available:
			return autoResetNext{none: "the account holds no reset credit"}
		}
		return autoResetNext{kind: autoResetKindCodexCredit}
	}
	state := s.AccountRef.cachedClaudeResetState(account.ID, account.Token)
	if state.status == nil {
		if again, ok := s.claimAgain(account, now); ok && moment == autoResetBeforeExpiry {
			return again
		}
		next := autoResetNext{none: "the account's saved resets have not been read"}
		// The hold outlives a block that cannot be read (resetHeldUntil).
		if held := s.scheduler().ScoreFor(schedulerAccountProvider(accounts.ProviderClaude), account.ID).ResetHeldUntil; !held.IsZero() {
			next.expiresAt = rfc3339(held)
		}
		return next
	}
	first := agentclaude.ResetInfo(state.status, now)
	grant, refusal := chooseClaudeResetGrant(state.status, "", now)
	belowLimit := claudeGrantWaitsOnlyForALimit(state.status, grant, now)
	if refusal != "" && !(moment != autoResetOnAReading && belowLimit) {
		if first.NotUsableWhy != "" {
			refusal += " (its block says " + first.NotUsableWhy + ")"
		}
		return autoResetNext{none: refusal, expiresAt: first.ExpiresAt}
	}
	_, firstSoon := aboutToExpire(first.ExpiresAt, now)
	if _, soon := aboutToExpire(grant.EndsAt, now); moment == autoResetBeforeExpiry && firstSoon && !soon {
		return autoResetNext{none: "the reset about to expire is not the one Anthropic offers next, and only that one can be claimed", expiresAt: first.ExpiresAt}
	}
	return autoResetNext{kind: claudeKind(*grant), id: grant.ID, expiresAt: grant.EndsAt, left: grant.ResetsLeft, what: "clears " + strings.Join(grant.Clears, ", "), belowLimit: belowLimit}
}

// claimAgain is the reset of the account's last claim when that is about to expire
// and used nothing as far as anybody knows. A claim outdates every block read
// before it, an idle daemon reads none after it, and a restart forgets the list of
// credits. The claim reads before it sends (§160.2, §170.4).
func (s Server) claimAgain(account accounts.Account, now time.Time) (autoResetNext, bool) {
	last := s.autoResetLatchNow(autoResetKey(account), nil)
	_, soon := aboutToExpire(last.ExpiresAt, now)
	return autoResetNext{kind: autoResetKind(last.Kind), id: last.Reset, expiresAt: last.ExpiresAt, belowLimit: last.BelowLimit}, soon && (last.usedNothing() || last.open(now))
}

// claudeGrantWaitsOnlyForALimit reports a next grant whose block says it
// cannot be used only because the account was not at a limit when the block
// was read. At the wall the account is at one, and a claim reads the block
// again before it sends anything. In its last hour the grant is lost if nobody
// tries, and Anthropic's refusal uses nothing.
func claudeGrantWaitsOnlyForALimit(status *agentclaude.ResetStatus, next *agentclaude.ResetGrant, now time.Time) bool {
	if next == nil || next.ID != status.NextGrantID || !status.Eligible || agentclaude.ResetStatusUnread(status) || status.AtLimit || next.UsableNow || !next.UseRequiresLimit {
		return false
	}
	if until, ok := agentclaude.ParseResetTime(status.CooldownUntil); ok && now.Before(until) {
		return false
	}
	grant := *next
	grant.UsableNow = true
	return claudeResetGrantUnusable(grant, status, now) == ""
}

// autoResetCodexCredit names the credit a claim on account would spend: the
// available one that expires soonest, as the claim itself picks it
// (accounts.FirstAvailableRateLimitResetCredit). The list is read at most
// once per autoResetCreditListEvery per account, also when it runs out of its time.
func (s Server) autoResetCodexCredit(ctx context.Context, memory *autoResets, account accounts.Account, now time.Time) autoResetNext {
	key := selectacct.ScoreKey(schedulerAccountProvider(accounts.ProviderCodex), account.ID)
	memory.mu.Lock()
	cached, ok := memory.credits[key]
	memory.mu.Unlock()
	if !ok || now.Sub(cached.at) >= autoResetCreditListEvery {
		mode, _ := AutoReset()
		over := s.claimWaits(mode != AutoResetReal, account, "")
		credits, _, err := s.AccountRef.readCodexCredits(ctx, account)
		if err != nil {
			over(err.Error())
		}
		over("")
		cached = autoResetCreditList{at: now, err: err}
		if cached.credit, cached.found = accounts.FirstAvailableRateLimitResetCredit(credits); err == nil || ranOut(err) && ctx.Err() == nil {
			memory.mu.Lock()
			memory.credits[key] = cached
			memory.mu.Unlock()
		}
	}
	if cached.err != nil {
		return autoResetNext{none: "the account's reset credits could not be listed: " + cached.err.Error()}
	}
	if !cached.found {
		return autoResetNext{none: "the account holds no reset credit that can be redeemed now"}
	}
	return autoResetNextCredit(cached.credit)
}

// autoResetNextCredit is credit as the next reset a claim would spend.
func autoResetNextCredit(credit accounts.RateLimitResetCredit) autoResetNext {
	next := autoResetNext{kind: autoResetKindCodexCredit, id: credit.ID, expiresAt: credit.ExpiresAt, left: 1}
	if resetType := strings.TrimSpace(credit.ResetType); resetType != "" && resetType != codexRateLimitsResetType {
		next.kind, next.what = autoResetKindUnknown, "reset_type "+resetType
	}
	return next
}

// codexRateLimitsResetType is the reset_type of the Codex credits the code
// knows: they reset the account's rate limits.
const codexRateLimitsResetType = "codex_rate_limits"

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }
