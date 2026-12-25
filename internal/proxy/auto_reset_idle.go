package proxy

import (
	"fmt"
	"slices"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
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
// yet, unless it sent nothing: such a claim is tried again every
// autoResetClaimFloor, and would keep the others waiting for good. So does an
// account that takes new sessions, here or on a peer, with all of meter left.
func (s Server) goesBefore(account accounts.Account, meter autoResetMeter, now time.Time) string {
	provider := accountProviderOrCodex(account)
	for _, other := range oauthAccounts(s.accountList()) {
		if other.ID == account.ID || accountProviderOrCodex(other) != provider {
			continue
		}
		last := s.autoResetLatchNow(autoResetKey(other), nil)
		if (last.Sent || !last.Finished) && now.Sub(last.StartedAt) < autoResetClaimFloor {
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
			verdict := row.Normalized.NewSession
			if accountProviderFor(accounts.Provider(row.Provider)) != provider || verdict == nil || !verdict.Eligible {
				continue
			}
			if status := row.budgetRow(usage.At, nil); whole(status, meter) {
				return unusedWords(meter, autoResetLabel(&status, row.ID))
			}
		}
	}
	return ""
}
