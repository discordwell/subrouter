package proxy

import (
	"fmt"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
	"github.com/discordwell/subrouter/session"
)

// No session is ever placed on an empty account, so nothing on the account asks
// for its saved reset (PATCHES §157). The pool's need on the meter the reset
// gives back asks for it, one account at a time: a claim cannot be undone, and
// the next one waits until the last has taken work.

// unused reports a meter with nothing spent, by the 1% step a Claude meter
// moves by.
func unused(meter autoResetMeter, readings map[autoResetMeter]autoResetReading) bool {
	reading, read := readings[meter]
	return read && 1-reading.left < autoResetExpiryGain
}

// whole reports a row with nothing spent of meter: by its last reading, or by the
// claim that gave it back when nobody has read it since (PATCHES §171.2).
func whole(row AccountUsageStatus, meter autoResetMeter) bool {
	provider := accountProviderFor(row.Provider)
	return time.Since(row.UsageFetchedAt) < usageStatusLastGoodTTL && unused(meter, autoResetReadingsIn(provider, row.Windows, row.UsageFetchedAt)) ||
		slices.ContainsFunc(row.Windows, func(window accounts.UsageWindow) bool {
			of, ok := autoResetMeterOf(provider, window)
			return ok && of == meter && window.FromClaim
		})
}

func unusedWords(meter autoResetMeter, label string) string {
	return fmt.Sprintf("%s has all of %s left", label, meter.words())
}

// goesBefore says why another account of the pool goes before account, which is
// empty with no session on it, or "" when none does. An automatic claim of this
// daemon under autoResetClaimFloor ago does, since a reading may not show it
// yet, unless it sent nothing or is over (isOver): such a claim is tried again every
// autoResetClaimFloor, and would keep the others waiting for good. So does an
// account that takes new sessions, here or on a peer, with all of meter left.
func (s Server) goesBefore(account accounts.Account, meter autoResetMeter, now time.Time) string {
	provider := accountProviderOrCodex(account)
	for _, other := range oauthAccounts(s.accountList()) {
		if other.ID == account.ID || accountProviderOrCodex(other) != provider {
			continue
		}
		last := s.autoResetLatchNow(autoResetKey(other), nil)
		if (last.Sent && !last.isOver() || !last.Finished) && now.Sub(last.StartedAt) < autoResetClaimFloor {
			return fmt.Sprintf("the claim on %s started at %s, under %s ago", autoResetLabel(s.autoResetRow(other), other.ID), rfc3339(last.StartedAt), autoResetClaimFloor)
		}
	}
	scheduler := s.selectionScheduler("", "")
	for _, row := range s.ownRows() {
		if row.ID == account.ID || accountProviderFor(row.Provider) != provider || !whole(row, meter) {
			continue
		}
		if verdict := newSessionVerdictForRow(scheduler, schedulerAccountProvider(provider), row, now); verdict != nil && verdict.Eligible {
			return unusedWords(meter, autoResetLabel(&row, row.ID))
		}
	}
	why := ""
	s.anyPeerRow(func(verdict *selectacct.NewSessionVerdict, row AccountUsageStatus) bool {
		if accountProviderFor(row.Provider) != provider || verdict == nil || !verdict.Eligible || !whole(row, meter) {
			return false
		}
		why = unusedWords(meter, autoResetLabel(&row, row.ID))
		return true
	})
	return why
}

// claimUnderWay is the claim that has not ended on another account of account's provider,
// when this process makes it, and that account in words, "" for none. Another worker's,
// and one by hand, are known by their record, for as long as a turn waits for a claim.
func (s Server) claimUnderWay(account accounts.Account, now time.Time) (*autoResetClaim, string) {
	provider := accountProviderOrCodex(account)
	for _, other := range oauthAccounts(s.accountList()) {
		if other.ID == account.ID || accountProviderOrCodex(other) != provider {
			continue
		}
		running, last := s.autoResetRunningClaim(other), s.autoResetLatchNow(autoResetKey(other), nil)
		if running != nil || !last.StartedAt.IsZero() && !last.Finished && now.Sub(last.StartedAt) < autoResetWaitFor(provider) {
			return running, fmt.Sprintf("the claim on %s has not ended yet", autoResetLabel(s.autoResetRow(other), other.ID))
		}
	}
	return nil, ""
}

// needOfASpentPool is the need of a pool in which nobody has room (hasRoom): whatever it
// burned until now, there is no rest of it that could carry the work.
var needOfASpentPool = MeterNeed{Answer: ResetNeedYes, Window: "1h", Pressure: map[string]Pressure{"1h": {state: pressureAllAtLimit}},
	Why: "nobody else has 1% of it left now"}

// hasRoom reports an account that can take chats which spend meter, by its last
// readings. One that was not read may. What comes back within five hours is no lack of a
// week, and a chat on Fable needs both meters.
func hasRoom(meter autoResetMeter, readings map[autoResetMeter]autoResetReading, now time.Time) bool {
	spent := func(meter autoResetMeter) bool {
		reading, read := readings[meter]
		return read && reading.left < autoResetNearEmptyLeft && reading.roll.Sub(now) > codexFiveHourWindow
	}
	return !spent(autoResetWeek) && !spent(meter)
}

// poolSpent reports that chats which need the reset f is about are at work, and that no
// account but this one, which is spent, has room for them. One whose login is over, or
// that takes pinned chats only, has none.
func (s Server) poolSpent(account accounts.Account, f autoResetFacts) bool {
	provider, meter := accountProviderOrCodex(account), f.next.kind.meter()
	needs := func(chat session.Assignment) bool {
		switch f.next.kind {
		case autoResetKindFable:
			return chat.MainModel == agentclaude.FableFeature
		case autoResetKindWeek:
			return chat.MainModel != "" // Haiku goes on without a week, and is no main model
		}
		return true
	}
	if f.moment != autoResetAtTheWall && !s.warmSession(provider, needs) {
		return false
	}
	room := func(row AccountUsageStatus) bool {
		return accountProviderFor(row.Provider) == provider && row.ID != account.ID &&
			hasRoom(meter, autoResetReadingsIn(provider, row.Windows, row.UsageFetchedAt), f.now)
	}
	for _, row := range s.ownRows() {
		other, own := s.autoResetOwnAccount(provider, row.ID)
		if _, refused := s.refusedLogin(other); refused || !own || s.pinOnlyAccount(other.ID) || !room(row) {
			continue
		}
		// A turn may have met its limit since the reading.
		if until, marked := s.SchedulerRef.ExhaustedUntilFor(schedulerAccountProvider(provider), other.ID, ""); !marked || until.Sub(f.now) <= codexFiveHourWindow {
			return false
		}
	}
	return !s.anyPeerRow(func(verdict *selectacct.NewSessionVerdict, row AccountUsageStatus) bool {
		return (verdict == nil || verdict.Reason != selectacct.VerdictPinOnly) && room(row)
	})
}

// anyPeerRow reports whether is holds for an account on the last page of any box, no
// older than usageBurnPeerMaxAge.
func (s Server) anyPeerRow(is func(*selectacct.NewSessionVerdict, AccountUsageStatus) bool) bool {
	for _, p := range s.peers() {
		usage := p.cachedUsage()
		if len(usage.Body) == 0 || time.Since(usage.At) > usageBurnPeerMaxAge {
			continue
		}
		rows, err := p.decoded.rows(usage.Body)
		if err != nil {
			continue
		}
		for _, row := range rows {
			if is(row.Normalized.NewSession, row.budgetRow(usage.At, nil)) {
				return true
			}
		}
	}
	return false
}
