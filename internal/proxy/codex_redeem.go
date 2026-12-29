package proxy

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// rateLimitResetCandidate is a stored OAuth account that is cooked on its
// weekly window and has a reset credit, with the windows seen when it was picked.
type rateLimitResetCandidate struct {
	account       accounts.Account
	before        []accounts.UsageWindow
	wait          int64
	creditExpires time.Time
}

// weeklyResetWait is how long a cooked account waits for its weekly window
// to reset on its own (0 when it is not cooked).
func weeklyResetWait(windows []accounts.UsageWindow) int64 {
	window, _ := accounts.WeeklyCookedWindow(windows)
	return window.ResetAfterSeconds
}

// redeemAsk is what a caller of redeemAccount wants. Its zero value is the rule of
// the sweep and the smart pick: only an account that is cooked on its week, and no
// waiting.
type redeemAsk struct {
	// dryRun says whether a credit would be redeemed, and redeems none.
	dryRun bool
	// anytime redeems an account that is not at its weekly limit too, and says so
	// (EarlyUse): `sr codex reset` (PATCHES §46.8) and automatic claims.
	anytime bool
	// patient waits out a 429 to the consume (§170.2).
	patient bool
	// approve, when set, decides again just before the consume, under the claim lock,
	// on the live windows and the very credit that goes. An error declines.
	approve func(live []accounts.UsageWindow, credit accounts.RateLimitResetCredit, now time.Time) error
	// auto is the automatic claim that asks, and byHand somebody who named the
	// account.
	auto   *autoResetClaim
	byHand bool
	// seen is what he saw of it (§170.6).
	seen *SeenReset
	// since is when the account was found at its limit (autoResetFacts.spentSince).
	since time.Time
}

const (
	// CodexRedeemBudget bounds one patient redeem: two usage reads, the credit
	// list, and the consume with its waits. The CLI waits longer than this.
	CodexRedeemBudget = 3 * time.Minute
	// codexRedeemRateLimitBound is the most one redeem spends waiting out OpenAI's
	// 429s.
	codexRedeemRateLimitBound = 90 * time.Second
)

// redeemAccount is the one redeem. The live eligibility check and the consume run
// under the account's claim lock, so two redeems that overlap cannot both spend a
// credit on one reset. After a redeem whose answer got lost the next one asks first
// what became of it (last_claim.go).
func (s Server) redeemAccount(ctx context.Context, account accounts.Account, ask redeemAsk) RateLimitResetResult {
	ref, key := s.AccountRef, autoResetKey(account)
	result := RateLimitResetResult{Email: account.ID, Name: account.Label, DryRun: ask.dryRun}
	var earlier autoResetLatch
	asks := false
	if !ask.dryRun {
		unlock, err := ref.lockResetClaim(ctx, key)
		if err != nil {
			result.Error = "another redeem on this account was still running when this one gave up waiting for it; nothing was sent"
			return result
		}
		defer unlock()
		if earlier, asks = s.claimBefore(key, ask.auto); asks && earlier.Organization != "" && earlier.Organization != account.AccountID {
			asks = false // the record is of another login
		}
		if now := ref.sharedAutoResets().clock(); !ask.byHand && ask.auto == nil && !earlier.open(now) && now.Sub(earlier.sentAt()) >= claimShownWithin {
			asks = false // the usage page shows by now what became of it, and only who names the account is told
		}
		if asks {
			result.Lost, result.Unconfirmed = earlier.lost(true), true
		}
	}
	reset := ""
	if ask.auto != nil {
		reset = ask.auto.latch.Reset
	}
	over := s.claimWaits(ask.dryRun, account, reset)
	defer func() { over(result.Error) }()
	history := ref.history()
	before, beforeAt, err := ref.fetchCodexPage(ctx, ref.client, account, ask.since)
	if err == nil {
		history.observe(account, before.Windows, beforeAt)
		result.WindowsBefore = before.Windows
	} else if result.Error = err.Error(); !asks {
		return result
	}
	usageErr := err
	var credit accounts.RateLimitResetCredit
	proven := false
	if asks {
		credits, listedAt, err := ref.readCodexCredits(ctx, account)
		if err != nil {
			result.Lost.Why = "the account's credits cannot be read, " + err.Error()
			result.Error = earlier.notKnown(result.Lost.Why)
			return result
		}
		listing, listed := earlier.codexListing(credits, before.Windows, ref.sharedAutoResets().askedAt(listedAt))
		fate := earlier.fate(listing)
		proven = fate == claimUnused
		switch {
		case fate == claimUsed:
			s.codexResetFoundUsed(account, listed, before.Windows, beforeAt, usageErr, &result)
			if ask.auto == nil {
				s.claimEnds(key, earlier, claimAnswer{landed: true, outcome: "the account's credits show it used", told: ask.byHand && ctx.Err() == nil,
					after: result.WindowsAfter, read: result.readAfter})
			}
			return result
		case usageErr != nil:
			return result
		case proven || ask.byHand && earlier.sameReset(listing):
			credit = listed
			if proven {
				result.Lost, result.Unconfirmed = nil, false
			}
		case earlier.ended(listing.asked):
			result.Error, result.Unconfirmed, result.Lost = earlier.notKnown(endedSince), false, nil
			if ask.byHand {
				s.claimEnds(key, earlier, claimAnswer{lost: true, outcome: earlier.Outcome, told: ctx.Err() == nil})
			}
			return result
		default:
			result.Lost.Why = stillListed("OpenAI's list of credits")
			result.Error = earlier.notKnown(result.Lost.Why)
			return result
		}
	}
	if left := before.ComplimentaryReset; !ask.dryRun && !asks && left != nil {
		if what := ask.seen.changed(accounts.ProviderCodex, before.Windows, left.Remaining); what != "" {
			result.Error = s.notAsSeen(account, earlier, what)
			return result
		}
	}
	if !rateLimitCooked(before) {
		if !ask.anytime {
			result.Error = "account is not cooked; skipping"
			return result
		}
		result.EarlyUse = true
	}
	// A page that says nothing of credits is no answer about them: the list, which is
	// read before a redeem, names them.
	if silent := before.ComplimentaryReset == nil && !ask.dryRun; !rateLimitHasCredit(before) && !silent {
		result.Eligible = false
		result.Error = "no rate-limit reset credits available"
		return result
	}
	result.Eligible = true
	if ask.dryRun {
		return result
	}
	if credit.ID == "" {
		var credits []accounts.RateLimitResetCredit
		if credits, _, err = ref.readCodexCredits(ctx, account); err == nil {
			var ok bool
			if credit, ok = accounts.FirstAvailableRateLimitResetCredit(credits); !ok {
				err = accounts.NoRateLimitResetCredit(account)
			}
		}
	}
	if err == nil {
		over("")
	}
	if err == nil && ask.approve != nil {
		err = ask.approve(before.Windows, credit, time.Now())
	}
	if err == nil && ctx.Err() != nil {
		err = errors.New("the caller went away before the redeem was sent; nothing was sent")
	}
	if err != nil {
		result.Error = err.Error()
		return result
	}
	kind := strings.TrimSpace(credit.ResetType)
	if kind == "" {
		kind = codexRateLimitsResetType
	}
	next := autoResetNextCredit(credit)
	goesOut := claimRequest{id: earlier.Request, organization: account.AccountID, kind: next.kind, reset: credit.ID, expiresAt: credit.ExpiresAt, left: 1}
	if goesOut.backUsed = backUsedOf(accounts.ProviderCodex, next.kind, before.Windows, beforeAt); asks && !proven {
		goesOut.backUsed = earlier.backUsed()
	}
	if !asks || goesOut.id == "" {
		goesOut.id = accounts.NewUUIDv4()
	}
	// Every redeem path comes through here, so every credit this daemon spends
	// is recorded (PATCHES §92.1).
	draft := history.startClaim(account, credit.ResetType, time.Now())
	// Once a request is out its answer is read, whatever its caller does.
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexRedeemRateLimitBound+time.Minute)
	defer cancel()
	pacer := &resetPacer{patient: ask.patient, bound: codexRedeemRateLimitBound}
	var sentAt time.Time
	for {
		s.claimGoesOut(account, ask.auto, goesOut)
		sentAt = time.Now()
		var redeemed accounts.RateLimitResetCredit
		redeemed, err = accounts.ConsumeRateLimitResetCredit(work, ref.client, account, credit, goesOut.id)
		var answered *accounts.RateLimitResetConsumeError
		result.usedNothing = errors.As(err, &answered) && answered.UsedNothing()
		if err == nil {
			credit = redeemed
		}
		// A 429 used nothing: wait it out and send the same request again.
		if answered == nil || answered.StatusCode != http.StatusTooManyRequests || !pacer.wait(ctx, answered.RetryAfter) {
			break
		}
		if s.Logger != nil {
			s.Logger.Warn("codex reset credit consume was rate limited; sending the same request again", "account", account.ID,
				"credit", credit.ID, "waited", pacer.waited.String())
		}
	}
	if err != nil {
		result.Error = err.Error()
		stands := asks && !proven && result.usedNothing
		if result.Unconfirmed = !result.usedNothing || stands; !result.usedNothing {
			// One look at the credits now may tell what the answer did not.
			sent := s.autoResetLatchNow(key, nil)
			result.Lost = sent.lost(false)
			if credits, listedAt, listErr := ref.readCodexCredits(work, account); listErr == nil {
				if listing, listed := sent.codexListing(credits, nil, ref.sharedAutoResets().askedAt(listedAt)); sent.fate(listing) == claimUsed {
					after, _, afterErr := ref.fetchCodexPage(work, ref.client, account, time.Time{})
					s.codexResetFoundUsed(account, listed, after.Windows, listedAt, afterErr, &result)
				}
			}
		}
		if !result.Unconfirmed && !result.FoundUsed {
			result.Lost = nil
		}
		history.finishClaim(draft, err.Error(), result.Reset)
		if ask.auto == nil {
			record := s.autoResetLatchNow(key, nil)
			if stands {
				record = earlier
			}
			s.claimEnds(key, record, claimAnswer{landed: result.Reset, refused: !result.Reset && !result.Unconfirmed, outcome: err.Error(),
				told: ctx.Err() == nil, after: result.WindowsAfter, read: result.readAfter})
		}
		return result
	}
	history.finishClaim(draft, "redeemed", true)
	result.Credit = &credit
	result.Reset, result.Unconfirmed, result.Lost = true, false, nil
	// The consume came back as a redeem: the credit is spent, whatever the
	// read after it gets (§102.1).
	ref.sharedHeldResets().forgetCredit(account.ID, credit.ID)
	ref.sharedAutoResets().claimLanded(key)
	s.noteResetClaimed(account, resetClaimed{kind: kind, block: codexBlockAfterRedeem(before.ComplimentaryReset),
		before: before.Windows, beforeAt: beforeAt, meters: codexGivenBack(before.Windows, sentAt)})
	// The 429 that cooked the account also paused its admission gate; every
	// redeem path comes through here, so the reset ends the pause here.
	s.admissionGate().clearAccount(schedulerAccountProvider(accounts.ProviderCodex), account.ID)
	result.readAfter.asked = time.Now()
	after, afterAt, err := ref.fetchCodexPage(work, ref.client, account, time.Time{})
	result.readAfter.measuredAt = afterAt
	if err != nil {
		result.readAfter.err = err
		s.armClaimFollowUp(account, result.readAfter)
	} else {
		history.observe(account, after.Windows, afterAt)
		// The read after the consume is a reading of the credits, as a sweep's
		// read is: its count replaces the block the redeem left, on every row
		// read before the redeem (blockOn, §102.2, part I).
		ref.noteResetBlockRead(accounts.ProviderCodex, account.ID, after.ComplimentaryReset, afterAt, readByClaim)
		result.WindowsAfter = after.Windows
	}
	if ask.auto == nil {
		s.claimEnds(key, s.autoResetLatchNow(key, nil), claimAnswer{landed: true, outcome: "redeemed", told: ctx.Err() == nil,
			after: result.WindowsAfter, read: result.readAfter})
	}
	return result
}

// codexResetFoundUsed answers a redeem with a list of credits after it that shows
// credit used, and the usage page that was asked for at. Routing and the pool learn of
// the redeem as from an answer (noteResetClaimed).
func (s Server) codexResetFoundUsed(account accounts.Account, credit accounts.RateLimitResetCredit, windows []accounts.UsageWindow, at time.Time, err error, result *RateLimitResetResult) {
	credit.Status = "redeemed"
	result.Eligible, result.Reset, result.Credit, result.FoundUsed, result.Unconfirmed, result.Error = true, true, &credit, true, false, ""
	memory := s.AccountRef.sharedAutoResets()
	last := memory.claimLanded(autoResetKey(account))
	if old := memory.pageBeforeClaim(account, windows, at); err == nil {
		err = old
	}
	s.noteResetClaimed(account, resetClaimed{kind: cmp.Or(strings.TrimSpace(credit.ResetType), codexRateLimitsResetType), before: windows, beforeAt: at, meters: codexGivenBack(windows, last.sentAt())})
	if result.readAfter = (resetReadAfter{asked: at, measuredAt: at, err: err}); err == nil {
		result.WindowsAfter = windows
	}
	s.AccountRef.sharedHeldResets().forgetCredit(account.ID, credit.ID)
	s.releaseAfterReset(account)
}

// rateLimitCooked reports whether an account is currently blocked by its
// account-wide weekly rate-limit window.
func rateLimitCooked(details accounts.CodexUsageDetails) bool {
	return accounts.WeeklyLimitCooked(details)
}

// rateLimitHasCredit reports whether usage advertised at least one redeemable
// rate-limit reset credit for the account.
func rateLimitHasCredit(details accounts.CodexUsageDetails) bool {
	return details.ComplimentaryReset != nil && details.ComplimentaryReset.Available
}
