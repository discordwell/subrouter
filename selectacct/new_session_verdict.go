package selectacct

import (
	"cmp"
	"encoding/json"
	"strconv"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// UnmeasuredRefugeeCap is the owner's original four refugees an account
// (PATCHES §67, D1), kept where no cap is measured or published.
const UnmeasuredRefugeeCap = 4

// New-session verdicts (PATCHES §31).
//
// A daemon that ranks ANOTHER daemon's accounts must not re-derive whether one may
// take a new session: that depends on the owning daemon's live sessions and
// holdouts, which are exactly what a peer cannot see. The 2026-09-27 incident was
// that re-derivation: the laptop read an account of the box as open with no live
// session, sent it about 23, and the box, which knew it was full, spread them onto
// accounts with nothing left in their 5h windows.
//
// So each daemon publishes its OWN answer, computed by the predicates Pick ranks
// by, and a peer consumes it verbatim. One implementation, read in two places.

// Verdict reasons. One vocabulary for the published verdict
// (usage-status normalized.new_session.reason) and the targeted-forward
// refusal (X-Subrouter-Target-Refused), so a log line on either daemon names
// the same clause the same way. The proxy adds the reasons only it can know
// (auth_invalid, unknown_account, machine_policy, not_oauth).
const (
	VerdictEligible       = "eligible"
	VerdictExhausted      = "exhausted"
	VerdictHoldout        = "holdout"
	VerdictAtCap          = "at_cap"
	VerdictShortFloor     = "short_floor"
	VerdictBurnProjection = "burn_projection"
	// VerdictQueueClosed is an account whose admission queue on some model
	// holds closed_queue waiters (PATCHES §72): no new session and no refugee
	// until it drains. Its warm sessions stay and queue.
	VerdictQueueClosed = "queue_closed"
	// VerdictPinOnly is an account that takes pinned sessions only (PATCHES
	// §98, pinned_only): no new session, refugee or failover
	// from the pool, here or from a peer. A pin by name is still served.
	VerdictPinOnly = "pin_only"
)

// NewSessionVerdict is one daemon's answer, for one of its own accounts, to
// "may a peer place a NEW session here right now?", plus the facts a peer needs
// to rank it the way this daemon would.
//
// Every field is always serialised: false is an answer. A peer that finds the
// whole object absent is reading a row that nobody has measured.
type NewSessionVerdict struct {
	// Eligible: a peer may target a new session here. It is the router's own gate
	// and the budget model's offer, with one narrowing: an account at its number of
	// sessions is NOT eligible for a peer's new session. Locally such an account is
	// ranked last rather than refused, which differs only when nothing else is
	// routable. A peer cannot see that, and piling a peer's sessions past the
	// number is the incident this exists to stop (owner rule P1).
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
	// LiveSessions is the account's current concurrency on the publishing
	// daemon, by which the budget model counts.
	LiveSessions int `json:"live_sessions"`
	// AllowedSessions is how many sessions the account takes in all.
	AllowedSessions int `json:"allowed_sessions"`
	// FableHeld: an Opus turn here would spend the week that the account's unspent
	// Fable needs. Nothing sets it since 2026-12-22 (fable_week_hold.go).
	FableHeld bool `json:"fable_held"`
	// RefugeeCap is how many warm refugees the account takes (PATCHES §72),
	// computed by its owner. A peer places refugees on it up to this cap.
	RefugeeCap RefugeeCap `json:"refugee_cap"`
}

// RefugeeCap is a published refugee cap that remembers whether it was
// published at all: 0 is a cap (an account nearly drained takes no refugee),
// and absence is a daemon too old to publish one. Comparable, so a verdict
// read off the wire equals the one its owner computed.
type RefugeeCap struct {
	Slots     int
	Published bool
}

// Or is the cap, or legacy when none was published.
func (c RefugeeCap) Or(legacy int) int {
	if !c.Published {
		return legacy
	}
	return c.Slots
}

// MarshalJSON writes the cap as a number, or null when unpublished.
func (c RefugeeCap) MarshalJSON() ([]byte, error) {
	if !c.Published {
		return []byte("null"), nil
	}
	return strconv.AppendInt(nil, int64(c.Slots), 10), nil
}

// UnmarshalJSON reads a number as a published cap; null is unpublished, and
// an absent key never reaches here.
func (c *RefugeeCap) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*c = RefugeeCap{}
		return nil
	}
	var slots int
	if err := json.Unmarshal(data, &slots); err != nil {
		return err
	}
	*c = RefugeeCap{Slots: slots, Published: true}
	return nil
}

// NewSessionVerdict is the account's offer behind the gates, on this scheduler's
// working view of it (live debits, live session counts and reserves, as attached),
// with the SAME predicates Pick ranks by (PATCHES §146.3). A peer's account has its
// owner's.
func (s Scheduler) NewSessionVerdict(provider account.Provider, accountID string, now time.Time) NewSessionVerdict {
	score := s.score(provider, accountID)
	if published, ok := score.peerVerdict(); ok {
		return published
	}
	offer, most := score.offer(now)
	verdict := NewSessionVerdict{AtCap: offer.Standing == budget.Crowded, Evicted: score.evicted(), LiveSessions: score.LiveSessions,
		AllowedSessions: most, RefugeeCap: RefugeeCap{Slots: max(0, most-score.LiveSessions), Published: true}}
	full := ""
	switch offer.Standing {
	case budget.Unread:
		verdict.RefugeeCap.Slots = UnmeasuredRefugeeCap
	case budget.Crowded:
		full = VerdictAtCap
	case budget.Spent:
		full = VerdictExhausted
	}
	if score.queueClosed || score.pinOnly {
		verdict.RefugeeCap.Slots = 0
	}
	verdict.Reason = cmp.Or(score.gate(), full, VerdictEligible)
	verdict.Eligible = verdict.Reason == VerdictEligible
	return verdict
}

// Placed is the verdict once placed more new sessions are live on the account
// than its owner counted: the placements a decider has made there since the
// owner's body, which the owner's next body will count (PATCHES §117). An account
// that they bring to its number is at its cap, so it is no longer eligible. Every
// other clause is the owner's and stays.
func (v NewSessionVerdict) Placed(placed int) NewSessionVerdict {
	if placed <= 0 {
		return v
	}
	v.LiveSessions += placed
	if v.AllowedSessions <= 0 || v.LiveSessions < v.AllowedSessions || v.AtCap {
		return v
	}
	v.AtCap = true
	if v.Eligible {
		v.Eligible, v.Reason = false, VerdictAtCap
	}
	return v
}
