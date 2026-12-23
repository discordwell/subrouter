package proxy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// No saved reset is lost to its expiry (PATCHES §142). An unused reset is gone
// once it expires, and §93's other two moments need the account at its limit
// first. So the background pass claims a reset that is about to expire,
// however much is left.
//
// Owner, 2026-12-21: "If it's not automatically claimed, we 100% want to be
// claiming it right before expiration."

// autoResetBeforeExpiry is the moment the account's next reset is about to
// expire. It waits for no limit and no demand, and claimBeforeExpiry decides it
// in place of the under-1-percent condition (§93.1), §94's rule and §103's gate.
const autoResetBeforeExpiry autoResetMoment = "expiry"

const autoResetNotClaimedMessage = "auto reset: a saved reset is about to expire and is not claimed"

const (
	// autoResetExpiryLead is how long before its expiry a reset is claimed. A
	// claim that sent nothing, or that the provider refused (§160.2), is tried again
	// after autoResetClaimFloor, so an hour holds six tries, and an outage of 50
	// minutes leaves one. A longer lead costs budget: what the account burns
	// after the claim is not given back, 0.6% of a week an hour on pace and 4.7%
	// at the fastest seen.
	autoResetExpiryLead = time.Hour
	// autoResetLastMinutes is how long before its expiry a reset is claimed on
	// the last answered reading when no fresh one can be had (§169). It holds two
	// tries for each account.
	autoResetLastMinutes = 20 * time.Minute
	// autoResetExpiryGain is the least share of the meter such a claim must
	// add: the 1% step a Claude meter moves by, under which it reads unused.
	autoResetExpiryGain = 0.01
)

// aboutToExpire reads a reset's expiry, and reports whether it is still ahead
// of now by autoResetExpiryLead at most. A reset with no date never is.
func aboutToExpire(expiresAt string, now time.Time) (time.Time, bool) {
	expires, dated := accounts.HeldReset{ExpiresAt: expiresAt}.Expires()
	return expires, dated && expires.After(now) && expires.Sub(now) <= autoResetExpiryLead
}

// inLastMinutes reports a reset that expires in autoResetLastMinutes at most.
func inLastMinutes(expiresAt string, now time.Time) bool {
	expires, soon := aboutToExpire(expiresAt, now)
	return soon && expires.Sub(now) <= autoResetLastMinutes
}

// claimBeforeExpiry is whether to claim a reset of kind that expires at
// expires, given a reading of the meter it gives back, and why.
//
// A reset that keeps the roll gives back what is used and costs nothing. One
// that restarts the window moves every later roll forward by the time to this
// one, and throws away what is left: it adds the first, as a share of the
// window, less the second, which is nothing for an account on pace and a loss
// for one behind it. A meter that rolls before the reset expires gives itself
// back, so the claim waits for a reading after the roll, and is then worth what
// was spent since.
func claimBeforeExpiry(kind autoResetKind, reading autoResetReading, expires, now time.Time) (bool, string) {
	meter := kind.meter().words()
	restarts, known := kind.restartsClock().Restarts()
	switch {
	case !known:
		return false, "whether a claim restarts the seven days is not known, and such a reset is never claimed automatically"
	case restarts && reading.roll.IsZero():
		return false, "the roll of " + meter + " is not read, so what a claim adds is not known"
	case !reading.roll.IsZero() && !reading.roll.After(expires):
		return false, fmt.Sprintf("the roll of %s at %s comes first and gives it back free, so only a reading after the roll says what a claim adds",
			meter, rfc3339(reading.roll))
	}
	gain := 1 - reading.left
	why := fmt.Sprintf("a claim gives back the %.1f%% of %s that is used", gain*100, meter)
	if restarts {
		toRoll, length := reading.roll.Sub(now), cmp.Or(reading.length, usageMeterLength)
		skipped := float64(toRoll) / float64(length)
		gain = skipped - reading.left
		why = fmt.Sprintf("a claim skips the %s to the roll, %.1f%% of a %s window, and throws away the %.1f%% that is left",
			shortDuration(toRoll), skipped*100, shortDuration(length), reading.left*100)
	}
	if gain < autoResetExpiryGain {
		return false, why + ", which adds under 1%"
	}
	return true, why
}

// decideBeforeExpiry finishes d, the decision at the expiry moment, once the
// credential and the reset passed the checks every moment shares. A meter with
// no reading, or only an old one, is no reason to let the reset go: the claim
// reads it live before it sends.
func decideBeforeExpiry(f autoResetFacts, d AutoResetDecision) AutoResetDecision {
	meter := f.next.kind.meter()
	expires, _ := aboutToExpire(f.next.expiresAt, f.now)
	left, known, why := autoResetMeterLeft(f, meter)
	claim := true
	if d.Left = why; known {
		d.Left = fmt.Sprintf("%.1f%%", left*100)
		claim, why = claimBeforeExpiry(f.next.kind, f.readings[meter], expires, f.now)
	} else {
		why += ", so the claim reads it first"
	}
	d.Reason = fmt.Sprintf("the next reset is %s, about to expire at %s, in %s, and lost if it is not used by then",
		f.next.kind.words(), rfc3339(expires), shortDuration(expires.Sub(f.now)))
	if !claim {
		d.Reason += "; not claimed: " + why
		return d
	}
	d.Verdict = AutoResetWouldClaim
	d.Reason += "; a claim is due because it is about to expire, however much is left: " + why
	return d
}

// checkBeforeExpiry judges the claim again just before it is sent, on live, the
// meters of its own read, and on the expiry of the reset it would spend now. An
// old read stands in for one that could not be had (§169). What was spent since
// is not known, and a reset that keeps the roll costs nothing, so there the
// provider's answer decides, as on a claim by hand.
func (f autoResetFacts) checkBeforeExpiry(live map[autoResetMeter]autoResetReading, expiresAt string, now time.Time, old bool) error {
	meter := f.next.kind.meter()
	expires, soon := aboutToExpire(expiresAt, now)
	reading, read := live[meter]
	restarts, known := f.next.kind.restartsClock().Restarts()
	switch {
	case !soon:
		return fmt.Errorf("the reset it would spend expires at %q, not in the next %s", expiresAt, shortDuration(autoResetExpiryLead))
	case old && known && !restarts:
		return nil
	case !read:
		return fmt.Errorf("the live reading before the claim has no figure for %s", meter.words())
	}
	if claim, why := claimBeforeExpiry(f.next.kind, reading, expires, now); !claim {
		return errors.New("on the live reading before the claim, " + why)
	}
	return nil
}

// autoResetExpiring considers each of this daemon's own accounts whose next
// reset is about to expire. It starts one claim a pass, so accounts that reach
// one expiry together are claimed a pass apart, and it passes over an account
// whose last claim runs or rests (autoResetLatch.rests), so none holds up the
// rest. An account that gets no claim says why, in the log and in its
// last decision (§160.1).
//
// It goes by the accounts, not by the rows of the last usage sweep: a claim that
// lands drops those rows, and nothing brings them back until someone asks this
// daemon for its usage.
func (s Server) autoResetExpiring(ctx context.Context) {
	now := s.AccountRef.sharedAutoResets().clock()
	for _, account := range oauthAccounts(s.accountList()) {
		row := s.autoResetRow(account)
		next := s.autoResetNextFor(account, row, autoResetBeforeExpiry, now)
		if _, soon := aboutToExpire(next.expiresAt, now); !soon || s.autoResetRunningClaim(account) != nil ||
			s.autoResetLatchNow(autoResetKey(account), autoResetReadingsOf(row)).rests(autoResetBeforeExpiry, next.expiresAt, now) {
			continue
		}
		d, f := s.considerAutoReset(ctx, account, row, autoResetFacts{moment: autoResetBeforeExpiry, demand: true}, "")
		d.ResetExpiresAt = next.expiresAt
		if s.pinOnlyAccount(account.ID) {
			d.Verdict, d.Reason = AutoResetNoClaim, "a pin-only account's resets are claimed by hand only (§98)"
		}
		if s.actOnAutoReset(account, f, d) != nil {
			return
		}
		s.warnNotClaimed(account)
	}
}

// reasonFigures are the percentages, times and dates in a decision's reason.
var reasonFigures = regexp.MustCompile(`[0-9][0-9.hms]*`)

// warnNotClaimed logs that account's reset in its last hour is not claimed, when
// its last decision says so: once for each reset and reason, however the
// reason's figures move. A draining daemon says nothing, since the next worker
// claims.
func (s Server) warnNotClaimed(account accounts.Account) {
	d, _ := s.LastAutoResetDecision(accountProviderOrCodex(account), account.ID)
	if d.Verdict != AutoResetNoClaim || s.Logger == nil || s.Lifecycle.Draining() {
		return
	}
	line := strings.Join([]string{autoResetKey(account), d.ResetExpiresAt, reasonFigures.ReplaceAllString(d.Reason, "#")}, "\x00")
	memory := s.AccountRef.sharedAutoResets()
	memory.mu.Lock()
	_, said := memory.lines[line]
	memory.lines[line] = d.At
	memory.mu.Unlock()
	if !said {
		s.Logger.Warn(autoResetNotClaimedMessage, autoResetLineFields(d)...)
	}
}
