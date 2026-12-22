package selectacct

import (
	"time"

	"github.com/discordwell/subrouter/account"
)

// The Fable week hold (PATCHES §118). A Fable turn spends an account's Fable
// meter and its week; an Opus or Sonnet turn spends the week alone. An Opus
// session placed on an account with Fable left spends the week that Fable
// needs, and that Fable is lost at the weekly roll. So an account holds back
// the share of its week its unspent Fable meter still needs (FableWeekHold),
// and an Opus or Sonnet turn has room only above that line.
//
// 2026-11-29 owner, asked "Hold back week for Fable? Opus would stay off the
// share of an account's week that its unspent Fable needs, whenever another
// account can take the turn": "1) yes".
//
// The line is a ranking demotion within the accounts that can take the turn,
// never a refusal: an account at or under it ranks below every routable
// account that is not, and above every account that cannot take a new
// session. When every account that can take the turn is held, a held one
// takes it.

// fableHeld reports whether the account is at or under its Fable line at now:
// its MEASURED week left is at most the owner's reserve plus FableWeekHold.
// Measured, not WeeklyHeadroom: the live debit is a 5h-window unit (each
// routed request takes LiveDebitPerRequest, 2% of the week, off it), so a
// debited line would hold a busy account after a few requests and free it at
// the next reading. Zero WeeklyRemaining is unmeasured and holds nothing.
//
// The line is lifted where the router spends the week on purpose: in the 24h
// before the roll (inEndgameWindow), where whatever is left is lost; in a
// week-reset holder's early burndown (inResetBurndown), whose claim refills
// the week and the Fable meter alike; and on an account chosen to run its
// week to its limit for its next saved reset (§95.2). An early burndown on
// the account's pace (§110) does not lift it: that projection measures a burn
// the hold itself lowers, so it would lift and restore the line as Opus
// sessions came and went, and the 24h roll window lifts it in time for the
// drain.
//
// A peer's account is its owner's answer, read from its verdict.
func (s Score) fableHeld(now time.Time) bool {
	if verdict, ok := s.peerVerdict(); ok {
		return verdict.FableHeld
	}
	if !FableWeekHoldOn() || s.FableWeekHold <= 0 || s.WeeklyRemaining <= 0 {
		return false
	}
	if s.inEndgameWindow(now) || s.inResetBurndown(now) || (s.loading && s.ResetChoice.Meter == ResetChoiceWeek) {
		return false
	}
	return s.WeeklyRemaining <= s.Reserve+s.FableWeekHold
}

// FableHeld is fableHeld, exported so a reporter marks exactly the accounts
// routing holds for Fable instead of re-deriving the line.
func (s Score) FableHeld(now time.Time) bool {
	return s.fableHeld(now)
}

// heldForFable is fableHeld where it binds: on a scheduler that ranks an Opus
// or Sonnet turn with the switch on.
func (s Score) heldForFable(now time.Time) bool {
	return s.fableHoldBinds && s.fableHeld(now)
}

// HoldsForFable reports whether this scheduler ranks a turn the Fable line
// binds: an Opus or Sonnet turn (nonFableClaudeTurn; Haiku, Fable and every
// unscoped view are left alone) with §118's switch on. A scheduler that ranks
// on budget holds nothing back (PATCHES §146).
func (s Scheduler) HoldsForFable() bool {
	return s.nonFableClaudeTurn && !s.fableHoldIgnored && !s.onBudget && FableWeekHoldOn()
}

// FableHeld reports whether the account is held for Fable for the turn this
// scheduler ranks (PATCHES §118): an Opus or Sonnet turn, and the account at
// or under its Fable line. Selection releases a warm session from such an
// account, and moves it only to an account that can take the turn and is not
// held.
func (s Scheduler) FableHeld(provider account.Provider, accountID string) bool {
	return s.score(provider, accountID).heldForFable(s.clock())
}

// FableHoldKeptOff reports the account the ranking would have chosen if no
// account were held for Fable, when the hold kept the turn off it: ranked
// without the hold it leads, and ranked with it another account does. ok is
// false when the hold changed nothing, and on every scheduler it does not
// bind on.
func (s Scheduler) FableHoldKeptOff(candidates []account.Account) (keptOff account.Account, ok bool) {
	if !s.HoldsForFable() {
		return account.Account{}, false
	}
	now := s.clock()
	without := s
	without.fableHoldIgnored = true
	rankedWithout, err := without.rankAt(candidates, true, now)
	if err != nil {
		return account.Account{}, false
	}
	rankedWith, err := s.rankAt(candidates, true, now)
	if err != nil || accountKey(rankedWith[0]) == accountKey(rankedWithout[0]) {
		return account.Account{}, false
	}
	return rankedWithout[0], true
}

func accountKey(acct account.Account) string {
	return ScoreKey(acct.Provider, acct.ID)
}

// reasonFableHeld is the comparator's reason when the hold separated a pair.
const reasonFableHeld = "the other is held for Fable: an Opus or Sonnet turn there spends the week its unspent Fable meter needs"
