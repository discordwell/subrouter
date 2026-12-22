package selectacct

import (
	"cmp"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/budget"
)

// Ranking new sessions on internal/budget (PATCHES §146): the account whose
// budget is lost first goes first. The model is asked only about accounts that
// pass this package's gates (Score.gate), and an account the model has no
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
	offer, _ := s.score(acct.Provider, acct.ID).offer(now)
	return offer
}

// offer is the account as a place for one more session, and how many it can pay
// for in all. It counts the live sessions and the owner's reserve the scheduler
// has at this pick, and never a claim: whether one is made is decided
// elsewhere. For 15 minutes after a non-quota 429 the account takes no more
// than claudeEndgameMaxSessions.
func (s Score) offer(now time.Time) (offer budget.Offer, most int) {
	if s.Budget == nil {
		return budget.Offer{ID: s.AccountID, Standing: budget.Unread, Sessions: s.LiveSessions}, 0
	}
	holds := *s.Budget
	holds.Sessions, holds.Kept = s.LiveSessions, s.Reserve*holds.Meters[0].Size
	offer, most = holds.Unclaimed(s.quotaPool, now), holds.Most(s.quotaPool, now)
	if s.backpressured(now) && most > claudeEndgameMaxSessions {
		most = claudeEndgameMaxSessions
		if offer.Standing == budget.Open && s.LiveSessions >= most {
			offer.Standing = budget.Crowded
		}
	}
	return offer, most
}

// gate is why the account may take no new session whatever its budget, as a
// Verdict reason, or "". It reads the five-hour window as measured: the live
// debit is a guess at what the running sessions cost, and the model counts them
// itself. A weekly-only account has no such window.
func (s Score) gate() string {
	s.ShortHeadroom += s.shortDebit
	switch {
	case s.pinOnly:
		return VerdictPinOnly
	case s.exhausted():
		return VerdictExhausted
	case s.inHoldout():
		return VerdictHoldout
	case s.queueClosed:
		return VerdictQueueClosed
	case !s.WeeklyOnly && s.ShortHeadroom < MinShortHeadroomFloor:
		return VerdictShortFloor
	case !s.shortBurnSustainable():
		return VerdictBurnProjection
	}
	return ""
}

// budgetVerdict is NewSessionVerdict on a scheduler that ranks on budget. There
// is no drain and no Fable hold: an account is open, or its sessions are
// expected to use what it has.
func (s Score) budgetVerdict(now time.Time) NewSessionVerdict {
	offer, most := s.offer(now)
	verdict := NewSessionVerdict{AtCap: offer.Standing == budget.Crowded, Evicted: s.evicted(), LiveSessions: s.LiveSessions,
		AllowedSessions: most, RefugeeCap: RefugeeCap{Slots: max(0, most-s.LiveSessions), Published: true}}
	full := ""
	switch offer.Standing {
	case budget.Unread:
		verdict.RefugeeCap.Slots = UnmeasuredRefugeeCap
	case budget.Crowded:
		full = VerdictAtCap
	case budget.Spent:
		full = VerdictExhausted
	}
	if s.queueClosed || s.pinOnly {
		verdict.RefugeeCap.Slots = 0
	}
	verdict.Reason = cmp.Or(s.gate(), full, VerdictEligible)
	verdict.Eligible = verdict.Reason == VerdictEligible
	return verdict
}
