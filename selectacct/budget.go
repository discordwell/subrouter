package selectacct

import (
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/internal/providers"
)

// Ranking new sessions on internal/budget (PATCHES §146): the account whose
// budget is lost first goes first. The model is asked only about accounts that
// pass this package's gates (Score.gate), and an account the model has no
// current reading of ranks after every one known to have room.

// WithBudgets attaches what each of this daemon's accounts holds, keyed by
// ScoreKey. One that is not in it has no current reading. The map must not be mutated afterwards.
func (s Scheduler) WithBudgets(budgets map[string]*budget.Account) Scheduler {
	s.budgets = budgets
	return s
}

// WithWish has the account come first for the one chat that is placed, for as long as it
// takes chats: the launch of that chat names it.
func (s Scheduler) WithWish(provider account.Provider, accountID string) Scheduler {
	s.wished = ScoreKey(provider, accountID)
	return s
}

// Offer is the account as a place for one more session of the scheduler's
// model, as the agent sees it that asks.
func (s Scheduler) Offer(acct account.Account, now time.Time) budget.Offer {
	offer := s.offer(s.score(acct.Provider, acct.ID), now)
	switch {
	case providers.PaidKey(acct):
		offer.Standing = budget.Paid
	case acct.AuthMode == account.AuthModeAPIKey:
		offer.Standing = budget.Billed
	}
	return offer
}

func (s Scheduler) offer(score Score, now time.Time) budget.Offer {
	offer, _ := score.offer(now)
	offer.Wished = s.wished == ScoreKey(score.Provider, score.AccountID) && score.gate() == "" && offer.Standing < budget.Crowded
	offer.Last = score.Last && !offer.First && !offer.Wished // so nobody waits for a box who has said where to begin
	return offer
}

// offer is the account as a place for one more session, and how many it can pay
// for in all. It counts the live sessions and the owner's reserve the scheduler
// has at this pick, and never a claim: whether one is made is decided
// elsewhere.
func (s Score) offer(now time.Time) (offer budget.Offer, most int) {
	if s.onCredits() {
		return budget.Offer{ID: s.AccountID, Standing: budget.Credits, Room: 1, Sessions: s.LiveSessions}, 0
	}
	if s.onExtra() {
		return budget.Offer{ID: s.AccountID, Standing: budget.Paid, Room: 1, Sessions: s.LiveSessions}, 0
	}
	if s.Budget == nil {
		return budget.Offer{ID: s.AccountID, Standing: budget.Unread, Sessions: s.LiveSessions}, 0
	}
	holds := *s.Budget
	holds.Sessions, holds.Kept = s.LiveSessions, s.Reserve*holds.Meters[0].Size
	offer, most = holds.Unclaimed(s.quotaPool, now), holds.Most(s.quotaPool, now)
	if offer.Standing == budget.Spent && s.quotaPool == claudeOtherPoolKey && !s.exhausted() {
		// Its week is spent for the large models alone. This one goes on there, once no
		// other account has room.
		offer.Standing, offer.Room = budget.Crowded, s.WeeklyHeadroom*holds.Meters[0].Size
	}
	return offer, most
}

// gate is why the account may take no new session whatever its budget, as a
// Verdict reason, or "". A closed queue is the last, and the only one that stands
// in no other's way (UsableForStickySession). A weekly-only account has no five-hour window.
func (s Score) gate() string {
	switch {
	case s.pinOnly:
		return VerdictPinOnly
	case s.exhausted():
		return VerdictExhausted
	case s.inHoldout():
		return VerdictHoldout
	case !s.pastPlan() && !s.WeeklyOnly && s.ShortHeadroom < MinShortHeadroomFloor:
		return VerdictShortFloor
	case !s.pastPlan() && !s.shortBurnSustainable():
		return VerdictBurnProjection
	case s.queueClosed:
		return VerdictQueueClosed
	}
	return ""
}
