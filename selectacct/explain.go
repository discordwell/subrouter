package selectacct

import (
	"sort"
	"strings"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// Ranking explanation.
//
// The comparator below IS the comparator Pick sorts with -- both go through
// rankAt(), which sorts with compare(). There is deliberately no second
// implementation: a reporter that re-derives "why was this chosen" from the same
// numbers is a second ranking rule, it drifts the first time the real one changes,
// and a verifier written from the same misunderstanding agrees with itself.
// TestExplainMatchesPick pins the invariant that Explain's winner is Pick's winner
// across randomised pools.
//
// compare returns the decision AND the clause that made it, so the reason is a
// byproduct of the actual comparison rather than a reconstruction of it.

// Explanation is one account's place in the ranking, with the clause that put
// it ahead of the next account down.
type Explanation struct {
	Account account.Account
	// Score is the account's score as the comparator saw it -- after session
	// spread, live debits and the optimistic default for unscored accounts.
	Score Score
	// Reason names the comparator clause that decided this account outranks
	// the one below it. The last entry has no account below it and reports
	// "last". A reason of "tied; ordered by account id" is the honest terminal
	// case: nothing above it separated the two.
	Reason string
	// Usable mirrors the eligibility gate, so a caller can tell "ranked first
	// among candidates that can serve" from "ranked first among candidates
	// that cannot".
	Usable bool
}

// Explain ranks candidates exactly as Pick does and reports why. The clock is
// read once for the whole ranking, so no roll can move mid-sort.
func (s Scheduler) Explain(candidates []account.Account) ([]Explanation, error) {
	now := s.clock()
	sorted, err := s.rankAt(candidates, now)
	if err != nil {
		return nil, err
	}
	out := make([]Explanation, 0, len(sorted))
	for i, acct := range sorted {
		reason := "last"
		if i+1 < len(sorted) {
			// The clause that put THIS account ahead of the next one. Comparing
			// against the immediate successor is the only comparison that
			// actually happened in the ordering sense; comparing against the
			// winner would report a clause that never ran for this pair.
			_, reason = s.compare(acct, sorted[i+1], now)
		}
		score := s.score(acct.Provider, acct.ID)
		out = append(out, Explanation{
			Account: acct,
			Score:   score,
			Reason:  reason,
			Usable:  score.routableForNewSession(now),
		})
	}
	return out, nil
}

// rankAt sorts candidates best-first. Exposed to pick and explain only; both
// must go through it so neither can hold a private ordering.
func (s Scheduler) rankAt(candidates []account.Account, now time.Time) ([]account.Account, error) {
	if len(candidates) == 0 {
		return nil, ErrNoAccounts
	}
	sorted := append([]account.Account(nil), candidates...)
	sort.SliceStable(sorted, func(i, j int) bool {
		less, _ := s.compare(sorted[i], sorted[j], now)
		return less
	})
	return sorted, nil
}

// compare is the ranking rule: what this package's gates say of the two accounts,
// and then the budget model (PATCHES §146). It reports whether left sorts before
// right, and which clause decided.
func (s Scheduler) compare(left, right account.Account, now time.Time) (bool, string) {
	leftScore := s.score(left.Provider, left.ID)
	rightScore := s.score(right.Provider, right.ID)

	// Machine policy outranks everything, including the selection tier: an
	// account this machine may not use is not a candidate no matter how much
	// quota it has. This has to precede the tier comparison, or a capped
	// account sitting at full headroom (tier 0) outranks an eligible one that
	// is merely low (tier 2). Sorted last rather than dropped, so the caller
	// can still see it and say why.
	leftAllowed := s.machineAllows(left)
	rightAllowed := s.machineAllows(right)
	if leftAllowed != rightAllowed {
		return leftAllowed, "machine policy allows it and refuses the other"
	}
	leftTier := selectionTier(left, leftScore, now)
	rightTier := selectionTier(right, rightScore, now)
	if leftTier != rightTier {
		return leftTier < rightTier, "higher selection tier"
	}
	// Within a tier, an account shedding this pool's requests goes after the
	// ones that are not; fewer consecutive capacity failures first (upstream
	// 862a5a5, ported as written -- see capacity.go). Only a request whose
	// pool has live marks carries any (WithCapacityMarks), so this clause is
	// inert everywhere else, the pool board included.
	//
	// The position is upstream's: right after the selection tier. Upstream
	// has no machine-binding or budget clause; here the mark therefore
	// outranks both. That is intended: an account that is shedding the model
	// fails the request that lands on it, whatever machine slot or expiring
	// budget it would have saved, and the mark lasts minutes, not the rolling
	// month a binding does. A marked account is demoted, never excluded -- a
	// sole candidate, or a pool where every account carries the same count,
	// ranks exactly as it would unmarked.
	leftCapacity := s.CapacityFailures(left.Provider, left.ID)
	rightCapacity := s.CapacityFailures(right.Provider, right.ID)
	if leftCapacity != rightCapacity {
		return leftCapacity < rightCapacity, "not shedding this model's requests; the other is at capacity"
	}
	leftUsable := leftScore.routableForNewSession(now)
	rightUsable := rightScore.routableForNewSession(now)
	if leftUsable != rightUsable {
		return leftUsable, "can take a new session and the other cannot"
	}
	if leftUsable && rightUsable {
		// A machine slot is the scarcest resource here: it is held for a
		// rolling month, while quota refills weekly. So reusing an existing
		// binding outranks every quota consideration below.
		if s.machineActive() {
			leftBound := s.machineBound(left)
			rightBound := s.machineBound(right)
			if leftBound != rightBound {
				return leftBound, "this machine is already bound to it"
			}
			if !leftBound {
				// Neither is bound, so whichever we pick spends a slot. Pack:
				// spend it on an account that is ALREADY shared rather than
				// contaminating a pristine one.
				leftBindings := len(s.bindingsFor(left))
				rightBindings := len(s.bindingsFor(right))
				if leftBindings != rightBindings {
					return leftBindings > rightBindings, "already shared, so binding it costs no fresh slot"
				}
			}
		}
		// One clock and one account make an offer, so offers are in one order.
		leftOffer, rightOffer := s.offer(leftScore, now), s.offer(rightScore, now)
		if by := budget.Compare(leftOffer, rightOffer, now); by != 0 {
			first, winner, loser := leftOffer, leftScore, rightScore
			if by > 0 {
				first, winner, loser = rightOffer, rightScore, leftScore
			}
			why := first.Why(now)
			if !winner.Remote && loser.Remote && !s.poolsEqual {
				why += "; this machine's own counts double"
			}
			return by < 0, why
		}
	}
	return s.compareTied(left, right, leftScore, rightScore)
}

// compareTied orders two accounts nothing above it separated.
func (s Scheduler) compareTied(left, right account.Account, leftScore, rightScore Score) (bool, string) {
	// This machine's own account goes before a peer's with more headroom, for an
	// agent here. Inert within a single pool, where every candidate is local.
	if leftScore.Remote != rightScore.Remote && !s.poolsEqual {
		return !leftScore.Remote, "local pool preferred; their budgets tied"
	}
	// Sessions modulate headroom rather than outranking it.
	leftRoom := leftScore.spreadAdjusted(leftScore.Headroom)
	rightRoom := rightScore.spreadAdjusted(rightScore.Headroom)
	if leftRoom != rightRoom {
		return leftRoom > rightRoom, "more headroom after the live-session discount"
	}
	if s.poolsEqual {
		// Parked sessions are counted here for this daemon's accounts alone,
		// and an account's name is the same wherever it is ranked.
		if leftName, rightName := nameInItsPool(left.ID), nameInItsPool(right.ID); leftName != rightName {
			return leftName < rightName, "tied; ordered by account name"
		}
		return left.ID < right.ID, "tied; ordered by account id"
	}
	if leftScore.Sessions != rightScore.Sessions {
		return leftScore.Sessions < rightScore.Sessions, "carrying fewer sticky sessions"
	}
	// The honest terminal case. On a pool of untouched weekly-only accounts --
	// every Codex account reading 100% with rolls seconds apart -- nothing above
	// separates them and the ordering really is alphabetical. Saying so is more
	// useful than inventing a reason.
	return left.ID < right.ID, "tied; ordered by account id"
}

// nameInItsPool is the account's id on the daemon that holds it: a peer's
// candidate carries it after the last NUL.
func nameInItsPool(id string) string {
	return id[strings.LastIndexByte(id, 0)+1:]
}
