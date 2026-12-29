package selectacct

import (
	"cmp"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// New-session verdicts (PATCHES §31): whether one of this daemon's own accounts may take a
// new session now, by the predicates that Pick ranks by. Only the daemon that holds an
// account can say so, since it depends on what runs there. The 2026-09-27 incident was a
// laptop that worked it out from published numbers: it read an account of the box as open,
// sent it about 23 sessions, and the box, which knew it was full, spread them onto accounts
// with nothing left in their 5h windows. The refusal of a chat (selectTargetedAccount) and
// the offer to another box say the same, and the usage page shows it.

// Verdict reasons. One vocabulary for the page (usage-status
// normalized.new_session.reason), an offer's refusal and the refusal of a chat
// (X-Subrouter-Target-Refused). The proxy adds the reasons only it can know
// (auth_invalid, unknown_account, machine_policy, not_oauth).
const (
	VerdictEligible       = "eligible"
	VerdictExhausted      = "exhausted"
	VerdictHoldout        = "holdout"
	VerdictAtCap          = "at_cap"
	VerdictShortFloor     = "short_floor"
	VerdictBurnProjection = "burn_projection"
	// VerdictQueueClosed is an account whose admission queue on some model
	// holds closed_queue waiters (PATCHES §72): no new session until it
	// drains. Its warm sessions stay and queue.
	VerdictQueueClosed = "queue_closed"
	// VerdictPinOnly is an account that takes pinned sessions only (PATCHES
	// §98, pinned_only): no new session or failover
	// from the pool. A pin by name is still served.
	VerdictPinOnly = "pin_only"
	// VerdictOnCredits is an account that is past a limit and goes on with its credits: no chat gets there while a plan
	// has room.
	VerdictOnCredits = "on_credits"
	// VerdictOnExtraUsage is the same of a Claude account that goes on with its extra usage, which costs money.
	VerdictOnExtraUsage = "on_extra_usage"
)

// NewSessionVerdict is one daemon's answer, for one of its own accounts, to
// "may a NEW session be placed here right now?".
//
// Every field is always serialised: false is an answer. A row without the object is
// one that nobody has measured.
type NewSessionVerdict struct {
	// Eligible is the router's own gate and the budget model's offer, with one
	// narrowing: an account at its number of sessions is not eligible. Only when no
	// account anywhere has room does it take one more (placement.Crowded).
	Eligible bool `json:"eligible"`
	// Reason names the deciding clause; see the Verdict* constants.
	Reason string `json:"reason"`
	// AtCap: it has budget, and its running sessions are expected to use it.
	AtCap bool `json:"at_cap"`
	// Evicted: a session ALREADY on this account must leave it -- a spent
	// window or the owner's holdout (Scheduler.Evicted). This is the
	// continuing-session criterion (PATCHES §20), deliberately distinct from
	// !Eligible: a warm session stays on an account below the new-session
	// floor.
	Evicted bool `json:"evicted"`
	// LiveSessions is the account's current concurrency, by which the budget model counts.
	LiveSessions int `json:"live_sessions"`
	// AllowedSessions is how many sessions the account takes in all.
	AllowedSessions int `json:"allowed_sessions"`
}

// Takes is whether the account takes one more session, if only because no other has room.
func (v NewSessionVerdict) Takes() bool {
	return v.Eligible || v.Reason == VerdictAtCap || v.Reason == VerdictOnCredits || v.Reason == VerdictOnExtraUsage
}

// NewSessionVerdict is the account's offer behind the gates, on this scheduler's
// working view of it (live session counts and reserves, as attached), with the SAME predicates Pick ranks by (PATCHES §146.3).
func (s Scheduler) NewSessionVerdict(provider account.Provider, accountID string, now time.Time) NewSessionVerdict {
	score := s.score(provider, accountID)
	offer, most := score.offer(now)
	verdict := NewSessionVerdict{AtCap: offer.Standing == budget.Crowded, Evicted: score.evicted(), LiveSessions: score.LiveSessions,
		AllowedSessions: most}
	full := ""
	switch offer.Standing {
	case budget.Crowded:
		full = VerdictAtCap
	case budget.Credits:
		full = VerdictOnCredits
	case budget.Paid:
		full = VerdictOnExtraUsage
	case budget.Spent:
		full = VerdictExhausted
	}
	verdict.Reason = cmp.Or(score.gate(), full, VerdictEligible)
	verdict.Eligible = verdict.Reason == VerdictEligible
	return verdict
}
