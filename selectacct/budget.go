package selectacct

import (
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// Ranking new sessions on internal/budget (PATCHES §146): the account whose
// budget is lost first goes first. The model is asked only about accounts that
// pass this package's gates (Score.open), and an account the model has no
// current reading of ranks after every one known to have room.

// WithBudgets attaches what each of this daemon's accounts holds, keyed by
// ScoreKey; a peer's account carries its own on its score. An account that is
// in neither has no current reading. The map must not be mutated afterwards.
func (s Scheduler) WithBudgets(budgets map[string]*budget.Account) Scheduler {
	s.budgets = budgets
	return s
}

// RankOnBudget returns a scheduler that ranks new sessions on the accounts'
// budgets, or by the rules that came before them.
func (s Scheduler) RankOnBudget(on bool) Scheduler {
	s.onBudget = on
	return s
}

// RanksOnBudget reports which of the two s ranks by.
func (s Scheduler) RanksOnBudget() bool { return s.onBudget }

// QuotaPool is the ModelKey s was narrowed to by ForModel, "" for none.
func (s Scheduler) QuotaPool() string { return s.quotaPool }

// Offer is the account as a place for one more session of the scheduler's
// model.
func (s Scheduler) Offer(acct account.Account, now time.Time) budget.Offer {
	return s.score(acct.Provider, acct.ID).offer(now)
}

// offer goes by the live sessions and the owner's reserve the scheduler counts
// at this pick. It never counts on a claim: whether one is made is decided
// elsewhere.
func (s Score) offer(now time.Time) budget.Offer {
	if s.Budget == nil {
		return budget.Offer{ID: s.AccountID, Standing: budget.Unread, Sessions: s.LiveSessions}
	}
	holds := *s.Budget
	holds.Sessions, holds.Kept = s.LiveSessions, s.Reserve*holds.Meters[0].Size
	offer := holds.Unclaimed(s.quotaPool, now)
	if offer.Standing == budget.Open && s.backpressured(now) && s.LiveSessions >= claudeEndgameMaxSessions {
		offer.Standing = budget.Crowded
	}
	return offer
}

// open reports whether an account may take a new session at all, whatever its
// budget: no window is spent, its owner's reserve is not reached, its queue is
// open, it is not pin-only, and its five-hour window has more than the floor
// left and would last at its present burn. It reads that window as measured:
// the live debit is a guess at what the running sessions cost, and the model
// counts them itself.
func (s Score) open() bool {
	if s.evicted() || s.queueClosed || s.pinOnly {
		return false
	}
	if s.WeeklyOnly {
		return true
	}
	s.ShortHeadroom += s.shortDebit
	return s.ShortHeadroom >= MinShortHeadroomFloor && s.shortBurnSustainable()
}
