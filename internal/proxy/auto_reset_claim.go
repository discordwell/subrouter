package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/internal/fsutil"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §93.2: in real mode the daemon claims the reset §93.1 decided on,
// through the same claim functions the manual routes call (claudeReset,
// redeemAccount), while the turns for the account wait on it in the
// usage-limit retry transport; and it never claims twice.

const (
	// autoResetClaimFloor: never two automatic claims on one account within
	// it, whatever the readings say.
	autoResetClaimFloor = 10 * time.Minute
	// autoResetClaudeTime is what an automatic Claude claim has in all, from the wait
	// for the account's claim lock to the reading after it. claudeReset keeps
	// claudeResetClaimReserve of it for the last request and that reading.
	autoResetClaudeTime = 3 * time.Minute
	// autoResetBackUsed is how used a meter may read and count as back after
	// a claim: half. A reset gives the meter back whole (the week or Fable
	// meter reads 0%), so a reading near the limit after a claim says it did
	// not land, and settles nothing.
	autoResetBackUsed = 50.0
	// autoResetTurnWaits is the turn of a decision whose turn waits for the
	// claim on the same account.
	autoResetTurnWaits = "waits on the same account for the claim"

	autoResetClaimingMessage = "auto reset: claiming the next saved reset"
	autoResetFinishedMessage = "auto reset: claim finished"
)

// How long a turn waits on the same account for a claim, counted from when
// the claim started. Past it the turn gets today's answer and the claim goes
// on. Claude Code waits 600 s for an answer's headers (§58). Codex's redeem takes
// seconds, and with slow pages the time of four requests, the usage, the credits, the
// redeem and the usage after it, and of the end of what somebody else asked before
// (readPage). Vars only so tests do not sit through them.
var (
	autoResetClaudeWait = autoResetClaudeTime
	autoResetCodexWait  = CodexRedeemBudget
)

func autoResetWaitFor(provider accounts.Provider) time.Duration {
	if provider == accounts.ProviderClaude {
		return autoResetClaudeWait
	}
	return autoResetCodexWait
}

// autoResetClaim is one automatic claim in flight. Turns that wait on it read
// result once done is closed.
type autoResetClaim struct {
	// deadline is when the turns stop waiting.
	deadline time.Time
	// early is a claim on an account that is not at its limit (§142): its
	// turns are served as they come, and wait for nothing.
	early bool
	// latch is the account's record of this claim, as it stands once a request
	// goes out (claimGoesOut).
	latch  autoResetLatch
	done   chan struct{}
	result autoResetClaimResult
}

// autoResetClaimResult is what a claim came to.
type autoResetClaimResult struct {
	// landed: the provider says the reset was used.
	landed bool
	// after is what the reading after a landed claim showed; "" when the
	// claim did not land.
	after autoResetAfter
	// sent: a claim request may have reached the provider.
	sent bool
	// unsure: the provider's answer, to this claim or to the one that it asks
	// after, leaves it unknown whether the reset was used.
	unsure bool
	// used: the provider's answer says that the reset was used before this claim.
	used bool
	// refused: the provider's answer says the claim used nothing: one of
	// resetRefusals from Anthropic, RateLimitResetConsumeError.UsedNothing from
	// OpenAI.
	refused bool
	reason  string
}

// resetRefusals are Anthropic's answers that say a claim used nothing.
// already_used is not one: an earlier request may be what used the reset.
var resetRefusals = []string{agentclaude.ResetResultNotLimited, agentclaude.ResetResultIneligible, agentclaude.ResetResultCooldown,
	agentclaude.ResetResultAuthError, agentclaude.ResetResultRateLimited}

// autoResetAfter is what the reading after a landed claim showed (§99).
type autoResetAfter string

const (
	// autoResetAfterBack: a reading was taken and every meter the claim gives
	// back reads back (autoResetBackUsed). It settles the latch.
	autoResetAfterBack autoResetAfter = "back"
	// autoResetAfterSpent: a reading was taken and a meter still reads spent.
	autoResetAfterSpent autoResetAfter = "still_spent"
	// autoResetAfterNotTaken: no reading could be taken after the claim: the
	// read failed, served only figures read before it, or carried no figure
	// for a meter the claim gives back.
	autoResetAfterNotTaken autoResetAfter = "not_taken"
)

// servesInPlace reports a claim whose waiting turns go on the same account:
// the provider says it used the reset, and no reading after it says a meter
// is still spent. The provider's answer is the evidence when no reading could
// be taken; a turn sent again that meets the wall again gets today's answer,
// since the latch forbids a second claim.
func (r autoResetClaimResult) servesInPlace() bool {
	return r.landed && (r.after == autoResetAfterBack || r.after == autoResetAfterNotTaken)
}

// resetReadAfter is the account's usage read the claim functions take once
// the provider used a reset (afterClaudeReset, the read after a redeem). It
// never reaches a route's answer.
type resetReadAfter struct {
	// asked is when the read was asked for, after the reset was used.
	asked time.Time
	// measuredAt is when the figures it got were measured: before asked when
	// the usage endpoint was holding the account off and older figures were
	// served.
	measuredAt time.Time
	// servedOver is why older figures were served; err is why none were.
	servedOver, err error
}

// autoResetAfterOf judges the reading after a landed claim for meters, the
// meters the claim must give back, each back at backUsed percent used or less,
// and words it for the claim's reason.
func autoResetAfterOf(provider accounts.Provider, meters []autoResetMeter, backUsed float64, windows []accounts.UsageWindow, read resetReadAfter) (autoResetAfter, string) {
	notTaken := func(why string) (autoResetAfter, string) {
		return autoResetAfterNotTaken, "the reading after it could not be taken (" + why +
			"); the provider used the reset, so the waiting turns go on the same account"
	}
	switch {
	case read.err != nil:
		return notTaken(read.err.Error())
	case read.measuredAt.Before(read.asked):
		why := "the usage endpoint served only figures read before the claim"
		if read.servedOver != nil {
			why += ", after " + read.servedOver.Error()
		}
		return notTaken(why)
	}
	readings := autoResetReadingsIn(provider, windows, read.measuredAt)
	var missing []autoResetMeter
	for _, meter := range meters {
		reading, ok := readings[meter]
		switch {
		case !ok:
			missing = append(missing, meter)
		case (1-reading.left)*100 > backUsed:
			return autoResetAfterSpent, "the reading after it does not show " + autoResetMetersWords(meters) +
				" back, so the waiting turns get today's answer"
		}
	}
	if len(missing) > 0 {
		return notTaken("it carried no figure for " + autoResetMetersWords(missing))
	}
	return autoResetAfterBack, "the reading after it shows " + autoResetMetersWords(meters) + " back"
}

// waitFor waits for c's answer while ctx lasts, until its deadline, and only
// while the daemon is not draining. ok is false when the wait ended without
// the answer: the turn then gets today's answer.
func (c *autoResetClaim) waitFor(ctx context.Context, lifecycle *Lifecycle) (autoResetClaimResult, bool) {
	if c == nil {
		return autoResetClaimResult{}, false
	}
	select {
	case <-c.done:
		return c.result, true
	default:
	}
	timer := time.NewTimer(time.Until(c.deadline))
	defer timer.Stop()
	poll := time.NewTicker(lifecycleWaitPoll)
	defer poll.Stop()
	for !lifecycle.Draining() {
		select {
		case <-c.done:
			return c.result, true
		case <-ctx.Done():
			return autoResetClaimResult{}, false
		case <-timer.C:
			return autoResetClaimResult{}, false
		case <-poll.C:
		}
	}
	return autoResetClaimResult{}, false
}

// autoResetLatch is "never twice" for one account: its last claim, from when it
// started until a reading measured after that shows the meters it gives back
// are back. It is kept in the daemon's state directory too, so the next worker
// generation does not claim again without a reading. Since §170.4 a claim by hand
// is on it too, and it names the request (last_claim.go).
type autoResetLatch struct {
	Provider  accounts.Provider `json:"provider"`
	Account   string            `json:"account"`
	Kind      string            `json:"kind"`
	Reset     string            `json:"reset,omitempty"`
	Meters    []autoResetMeter  `json:"meters"`
	StartedAt time.Time         `json:"started_at"`
	// Finished is false while the claim runs, and stays false in the record
	// of a worker that left in the middle of one: such a claim counts as sent.
	Finished bool `json:"finished"`
	Sent     bool `json:"sent"`
	// Refused is a sent claim that the provider said used nothing. A record from a
	// build before §160.2, for Codex before §170.1, never says so, and counts as one
	// that may have landed.
	Refused bool `json:"refused,omitempty"`
	// BelowLimit is a try in the last hour of a reset that needs a limit, on an account
	// that was at none. One that used nothing holds back the next such try and no other
	// claim: it says nothing of an account that is at its limit.
	BelowLimit bool `json:"below_limit,omitempty"`
	// Landed is a claim whose reset is used, by the provider's answer or by a
	// reading after it. A record from before §170.4 never says so.
	Landed bool `json:"landed,omitempty"`
	// Request is the id that the claim's last request carried, SentAt when that
	// went out, Organization whom it was addressed to, and Left how many uses the
	// reset had then.
	Request      string    `json:"request,omitempty"`
	SentAt       time.Time `json:"sent_at,omitzero"`
	Organization string    `json:"organization,omitempty"`
	Left         int       `json:"left,omitempty"`
	// ByHand is a claim that somebody asked for, and Untold that nobody has heard
	// yet what became of it.
	ByHand bool `json:"by_hand,omitempty"`
	Untold bool `json:"untold,omitempty"`
	// TriedAt is when the daemon last tried to claim after it, and sent nothing.
	TriedAt time.Time `json:"tried_at,omitzero"`
	// ExpiresAt is when Reset expires.
	ExpiresAt string `json:"expires_at,omitempty"`
	// BackUsed is how used a meter may read and count as back when that is not
	// autoResetBackUsed: half of what it read before a claim on an account that
	// was not at its limit (§142). Without it a week claimed at 40% used would
	// read back at 40%, on a claim that never landed.
	BackUsed float64 `json:"back_used,omitempty"`
	// BackAt is when a reading measured after StartedAt showed every meter in
	// Meters back (backUsed).
	BackAt  time.Time `json:"back_at,omitzero"`
	Outcome string    `json:"outcome,omitempty"`
}

// usedNothing is a finished claim that sent nothing, or that the provider refused.
func (l autoResetLatch) usedNothing() bool {
	return l.Finished && (!l.Sent || l.Refused)
}

// rests reports a claim that started, or was tried again, under autoResetClaimFloor
// ago. One that was not answered counts from its last request, since a reading sooner
// after that can't prove its reset unused (fate). A try that sent nothing, before the
// last minutes of the reset that expires next, does not hold off the first one
// inside them (§169): it insisted on a fresh reading. A claim by hand that used
// nothing holds off none, and a try below the limit only the next one (BelowLimit).
func (l autoResetLatch) rests(moment autoResetMoment, next autoResetNext, now time.Time) bool {
	last, nothingSent := l.StartedAt, l.Finished && !l.Sent
	if l.unanswered() {
		last = l.sentAt()
	}
	if l.TriedAt.After(last) {
		last, nothingSent = l.TriedAt, true
	}
	if l.isOver() && !(l.BelowLimit && next.belowLimit && moment == autoResetBeforeExpiry) ||
		moment == autoResetBeforeExpiry && nothingSent && inLastMinutes(next.expiresAt, now) && !inLastMinutes(next.expiresAt, last) {
		return false
	}
	return now.Sub(last) < autoResetClaimFloor
}

// blocks says why l forbids an automatic claim of next at now, or "". Before a
// reset expires a refused claim holds only autoResetClaimFloor (§160.2), and so
// does one that is still open, for its own reset or, on Claude, for any: it asks a
// reading before it sends anything (§170.4). At the wall and on a reading both hold
// until a reading settles them. One that nobody knows to have landed holds back no
// other reset once its own has ended.
func (l autoResetLatch) blocks(moment autoResetMoment, next autoResetNext, now time.Time) string {
	switch {
	case l.StartedAt.IsZero():
		return ""
	case l.rests(moment, next, now):
		return fmt.Sprintf("never twice: the last %s on this account started at %s, and no other follows within %s",
			l.words(), l.StartedAt.UTC().Format(time.RFC3339), autoResetClaimFloor)
	case l.unsettled() && !(l.ended(now) && !l.Landed && !l.asksFor(next.id, next.expiresAt)) && !(moment == autoResetBeforeExpiry &&
		(l.usedNothing() || l.open(now) && (l.Reset == next.id || l.Provider == accounts.ProviderClaude))):
		return fmt.Sprintf("never twice: the %s sent at %s is not settled, and only a reading that shows %s back settles it",
			l.words(), l.sentAt().UTC().Format(time.RFC3339), autoResetMetersWords(l.Meters))
	case l.stillShown(next):
		return fmt.Sprintf("never twice: the %s sent at %s used this very reset, and the provider's page still lists it",
			l.words(), l.sentAt().UTC().Format(time.RFC3339))
	}
	return ""
}

// backUsedAfter is how used a meter may read and count as back after a claim that
// went by reading: half of what it read. One that was not read, or only before its
// roll, has to read unused, since how used it was at the claim is not known.
func backUsedAfter(reading autoResetReading, now time.Time) float64 {
	used := 1 - reading.left
	if reading.at.IsZero() || !reading.roll.IsZero() && !reading.roll.After(now) {
		used = 0
	}
	return min(autoResetBackUsed, max(used, autoResetExpiryGain)*100/2)
}

func (l autoResetLatch) backUsed() float64 {
	if l.BackUsed > 0 {
		return l.BackUsed
	}
	return autoResetBackUsed
}

func (l autoResetLatch) words() string {
	if l.ByHand {
		return "claim by hand"
	}
	return "automatic claim"
}

// unsettled is a claim that may have reached the provider, or is still
// running, that no reading since has shown back.
func (l autoResetLatch) unsettled() bool {
	return !l.StartedAt.IsZero() && (l.Sent || !l.Finished) && l.BackAt.IsZero() && !l.isOver()
}

// isOver is a claim by hand, or a try below the limit, that used nothing: it is no
// answer to a claim at the limit.
func (l autoResetLatch) isOver() bool { return (l.ByHand || l.BelowLimit) && l.usedNothing() }

// currentLatch is key's latch as a decision reads it: this worker's, or the
// one another worker stored if that claim started later, settled by readings.
// It keeps what it read and reports whether readings settled it. The caller
// holds m.mu.
func (m *autoResets) currentLatch(key string, stored autoResetLatch, readings map[autoResetMeter]autoResetReading) (autoResetLatch, bool) {
	latch := newerAutoResetLatch(m.latches[key], stored)
	settled := latch.settle(readings)
	if !latch.StartedAt.IsZero() {
		m.latches[key] = latch
	}
	return latch, settled
}

// autoResetLatchNow is key's latch as a decision on readings reads it.
func (s Server) autoResetLatchNow(key string, readings map[autoResetMeter]autoResetReading) autoResetLatch {
	stored, _ := s.loadAutoResetLatch(key)
	memory := s.AccountRef.sharedAutoResets()
	memory.mu.Lock()
	latch, settled := memory.currentLatch(key, stored, readings)
	memory.mu.Unlock()
	if settled {
		s.saveAutoResetLatch(key, latch)
	}
	return latch
}

// settle notes BackAt when readings, measured after the claim started, show
// every meter in Meters back. It reports a change.
func (l *autoResetLatch) settle(readings map[autoResetMeter]autoResetReading) bool {
	if l.StartedAt.IsZero() || !l.BackAt.IsZero() {
		return false
	}
	back, ok := autoResetMetersBack(l.Meters, l.backUsed(), readings, l.StartedAt)
	if ok {
		l.BackAt = back
	}
	return ok
}

// autoResetMetersBack reports whether every meter reads back (at most
// backUsed percent used) on a reading measured after since, and when the
// newest of those was measured.
func autoResetMetersBack(meters []autoResetMeter, backUsed float64, readings map[autoResetMeter]autoResetReading, since time.Time) (time.Time, bool) {
	var newest time.Time
	for _, meter := range meters {
		reading, ok := readings[meter]
		if !ok || !reading.at.After(since) || (1-reading.left)*100 > backUsed {
			return time.Time{}, false
		}
		if reading.at.After(newest) {
			newest = reading.at
		}
	}
	return newest, len(meters) > 0
}

func autoResetMetersWords(meters []autoResetMeter) string {
	words := make([]string, 0, len(meters))
	for _, meter := range meters {
		words = append(words, meter.words())
	}
	return strings.Join(words, " and ")
}

// autoResetClaimMeters are the meters a claim must give back for the turns to
// go to the same account: the one its kind gives back, and the one the moment
// found spent.
func autoResetClaimMeters(kind autoResetKind, f autoResetFacts) []autoResetMeter {
	meters := []autoResetMeter{kind.meter()}
	moment := f.wallMeter
	if f.moment == autoResetOnAReading {
		moment = f.readingMeter
	}
	if moment != "" && moment != kind.meter() {
		meters = append(meters, moment)
	}
	return meters
}

func autoResetKey(account accounts.Account) string {
	return selectacct.ScoreKey(schedulerAccountProvider(accountProviderOrCodex(account)), account.ID)
}

// autoResetRunningClaim is the automatic claim in flight on account, or nil.
func (s Server) autoResetRunningClaim(account accounts.Account) *autoResetClaim {
	if s.AccountRef == nil {
		return nil
	}
	memory := s.AccountRef.sharedAutoResets()
	memory.mu.Lock()
	defer memory.mu.Unlock()
	return memory.running[autoResetKey(account)]
}

// autoResetWaitBeforeSend is where a turn addressed to an account waits for
// the claim running on it before anything is sent, so it is neither sent to
// the limit nor moved off the account by the marks or the paused admission
// gate the limit left (§93.2).
func (s Server) autoResetWaitBeforeSend(ctx context.Context, provider accounts.Provider, id string) {
	claim := s.autoResetRunningClaim(accounts.Account{ID: id, Provider: provider})
	if claim != nil && claim.early {
		return
	}
	defer progressOf(ctx).errand()()
	claim.waitFor(ctx, s.Lifecycle)
}

// comesBack reports a reset that is being used for the account on which the session
// lives. No turn is sent there meanwhile, and one that nobody else takes is worth bringing
// again, for as long as a turn waits for a claim.
func (s Server) comesBack(provider accounts.Provider, agentType, sessionID string) bool {
	if s.Sessions == nil {
		return false
	}
	chat, _ := s.Sessions.Get(agentType, sessionID)
	claim := s.autoResetRunningClaim(accounts.Account{ID: chat.AccountID, Provider: provider})
	return claim != nil && !claim.early && time.Now().Before(claim.deadline)
}

// startAutoResetClaim starts the claim d decided on, unless the account's
// last automatic claim forbids it (never twice) or the daemon is draining;
// then it returns nil and why. A claim already running on the account is
// returned as it is.
func (s Server) startAutoResetClaim(account accounts.Account, f autoResetFacts, d AutoResetDecision) (*autoResetClaim, string) {
	if s.Lifecycle.Draining() {
		return nil, "the daemon is draining or shutting down, and starts no claim"
	}
	memory := s.AccountRef.sharedAutoResets()
	key := autoResetKey(account)
	stored, _ := s.loadAutoResetLatch(key)
	memory.mu.Lock()
	if claim := memory.running[key]; claim != nil {
		memory.mu.Unlock()
		return claim, ""
	}
	latch, settled := memory.currentLatch(key, stored, f.readings)
	if why := latch.blocks(f.moment, f.next, f.now); why != "" {
		memory.mu.Unlock()
		if settled {
			s.saveAutoResetLatch(key, latch)
		}
		return nil, why
	}
	kind := autoResetKind(d.Kind)
	claim := &autoResetClaim{deadline: time.Now().Add(autoResetWaitFor(d.Provider)), done: make(chan struct{})}
	claim.latch = autoResetLatch{Provider: d.Provider, Account: account.ID, Kind: d.Kind, Reset: d.Reset, ExpiresAt: d.ResetExpiresAt,
		Meters: autoResetClaimMeters(kind, f), StartedAt: f.now}
	if f.moment == autoResetBeforeExpiry {
		reading := f.readings[kind.meter()]
		claim.early = reading.left >= autoResetNearEmptyLeft
		claim.latch.BackUsed = backUsedAfter(reading, f.now)
		claim.latch.BelowLimit = f.next.belowLimit
	}
	if latch.open(f.now) || latch.Untold || latch.unanswered() && latch.asksFor(d.Reset, d.ResetExpiresAt) {
		// What somebody still has to ask about stays on record until a request
		// goes out.
		latch.TriedAt = f.now
	} else {
		latch = claim.latch
	}
	memory.running[key] = claim
	memory.latches[key] = latch
	d.Reason += "; claiming it now"
	memory.last[key] = d
	memory.mu.Unlock()
	// On disk before anything is sent: a worker that takes over in the middle
	// of the claim reads it as sent.
	s.saveAutoResetLatch(key, latch)
	if !s.AccountRef.startBackground(s.Lifecycle, func() { s.runAutoResetClaim(account, key, claim, f, d) }) {
		s.finishAutoResetClaim(key, claim, d, autoResetClaimResult{reason: "nothing was sent: the daemon began draining"})
		return nil, "the daemon is draining or shutting down, and starts no claim"
	}
	if s.Logger != nil {
		s.Logger.Warn(autoResetClaimingMessage, autoResetLineFields(d)...)
	}
	return claim, ""
}

// newerAutoResetLatch is the latch of the later claim, mine from this
// process or stored by another worker, with what either learned of it. Only the
// worker that made a claim writes how it ended, and one that took over in the
// middle of it learns that from the record.
func newerAutoResetLatch(mine, stored autoResetLatch) autoResetLatch {
	latch, other := mine, stored
	if stored.StartedAt.After(mine.StartedAt) || stored.StartedAt.Equal(mine.StartedAt) && (stored.Finished && !mine.Finished || stored.SentAt.After(mine.SentAt)) {
		latch, other = stored, mine
	}
	if latch.StartedAt.Equal(other.StartedAt) {
		if latch.BackAt.IsZero() {
			latch.BackAt = other.BackAt
		}
		if other.TriedAt.After(latch.TriedAt) {
			latch.TriedAt = other.TriedAt
		}
	}
	return latch
}

// runAutoResetClaim sends the claim and judges the claim functions' own
// reading after it.
func (s Server) runAutoResetClaim(account accounts.Account, key string, claim *autoResetClaim, f autoResetFacts, d AutoResetDecision) {
	var result autoResetClaimResult
	var after []accounts.UsageWindow
	var read resetReadAfter
	switch d.Provider {
	case accounts.ProviderClaude:
		result, after, read = s.autoResetClaimClaude(account, claim, d.Reset, f)
	case accounts.ProviderCodex:
		result, after, read = s.autoResetClaimCodex(account, claim, f)
	default:
		result.reason = "nothing was sent: no claim exists for provider " + string(d.Provider)
	}
	if result.landed {
		memory := s.AccountRef.sharedAutoResets()
		memory.mu.Lock()
		latch := memory.latches[key]
		memory.mu.Unlock()
		var words string
		result.after, words = autoResetAfterOf(d.Provider, latch.Meters, latch.backUsed(), after, read)
		result.reason += "; " + words
	}
	s.finishAutoResetClaim(key, claim, d, result)
}

// finishAutoResetClaim records what claim came to and lets the turns waiting
// on it go.
func (s Server) finishAutoResetClaim(key string, claim *autoResetClaim, d AutoResetDecision, result autoResetClaimResult) {
	memory := s.AccountRef.sharedAutoResets()
	memory.mu.Lock()
	now := memory.now()
	latch := memory.latches[key]
	// A try that sent nothing leaves the record that it asked about as it is, but for
	// a reading that shows its reset used.
	if latch.StartedAt.Equal(claim.latch.StartedAt) {
		latch.Finished, latch.Sent, latch.Refused, latch.Outcome = true, result.sent, result.refused, result.reason
	}
	if latch.Landed = latch.Landed || result.landed || result.used; result.landed {
		latch.Finished, latch.Outcome = true, result.reason
	}
	if result.after == autoResetAfterBack {
		latch.BackAt = now
	}
	memory.latches[key] = latch
	delete(memory.running, key)
	claim.result = result
	d.At, d.Verdict, d.Reason = now, AutoResetFailed, d.Reason+"; "+result.reason
	switch {
	case result.landed:
		d.Verdict = AutoResetClaimed
	case result.unsure:
		d.Verdict = AutoResetMayHaveLanded
	}
	memory.last[key] = d
	memory.mu.Unlock()
	close(claim.done)
	s.saveAutoResetLatch(key, latch)
	if s.Logger != nil {
		fields := append(autoResetLineFields(d), "verdict", string(d.Verdict), "landed", result.landed,
			"back", result.after == autoResetAfterBack, "sent", result.sent)
		if result.after != "" {
			fields = append(fields, "reading_after", string(result.after))
		}
		s.Logger.Warn(autoResetFinishedMessage, fields...)
	}
}

// autoResetClaimClaude claims grant on account through the manual route's
// claudeReset, which takes the account's claim lock, reads the block live
// unless the cached one is claimable, refuses any grant but Anthropic's next
// (so a grant the decision did not judge is never claimed), reuses a
// request_id that may have landed, and reads the account again after a
// reset. At a reading moment it reads the account live first (§94.2), as the
// Codex claim does: the meter the moment found must still read at least 99.5%
// used, so a week that rolled since the reading is not claimed on, and while
// the owner's condition is on the reset's meter must have under 1% left. At
// the wall the refusal is the evidence, and nothing more is read. At either
// moment §103's gate is judged again on the read the claim goes by, just
// before it sends (holdBeforeSend). Before the reset expires it reads live too,
// and checkBeforeExpiry judges that read alone (§142). In the last minutes the
// last answered read stands in for a live one that fails (§169). It returns what
// came of it and the reading after it.
func (s Server) autoResetClaimClaude(account accounts.Account, running *autoResetClaim, grant string, f autoResetFacts) (autoResetClaimResult, []accounts.UsageWindow, resetReadAfter) {
	work, cancelWork := context.WithTimeout(context.Background(), ClaudeResetBudget)
	defer cancelWork()
	caller, cancelCaller := context.WithTimeout(work, autoResetClaudeTime)
	defer cancelCaller()
	claim, asked := false, time.Now()
	memory := s.AccountRef.sharedAutoResets()
	request := ClaudeResetRequest{Account: account.ID, ConfirmAccount: account.ID, DryRun: &claim, GrantID: grant, auto: running, since: f.spentSince(),
		readLive: f.moment != autoResetAtTheWall, lastHour: f.moment == autoResetBeforeExpiry, lastMinutes: f.moment == autoResetBeforeExpiry && inLastMinutes(f.next.expiresAt, memory.clock())}
	request.check = func(windows []accounts.UsageWindow, at time.Time) error {
		live := autoResetReadingsIn(accounts.ProviderClaude, windows, at)
		if f.moment == autoResetBeforeExpiry {
			now := memory.clock()
			err := f.checkBeforeExpiry(live, f.next.expiresAt, now, at.Before(asked))
			if err == nil {
				memory.noteClaimGoesBy(running, live[f.next.kind.meter()], now)
			}
			return err
		}
		if f.moment == autoResetOnAReading {
			if moment, read := live[f.readingMeter]; !read || (1-moment.left)*100 < autoResetReadingUsed {
				return fmt.Errorf("the live reading before the claim no longer says %s is at least 99.5%% used", f.readingMeter.words())
			}
			meter := f.next.kind.meter()
			if left, read := live[meter]; f.nearEmpty && (!read || left.left >= autoResetNearEmptyLeft) {
				return fmt.Errorf("refused by the under-1-percent condition on the live reading of %s before the claim", meter.words())
			}
		}
		return f.holdBeforeSend(live, memory.clock())
	}
	response, code := s.claudeReset(work, caller, request)
	answered := response.Result
	if response.Reason != "" {
		answered += " (" + response.Reason + ")"
	}
	switch {
	case response.Result == agentclaude.ResetResultReset && response.FoundUsed:
		return autoResetClaimResult{landed: true, sent: true, reason: "Anthropic's answer got lost, and its usage page shows that the reset is used"}, response.WindowsAfter, response.readAfter
	case code != http.StatusOK || !response.Claimed:
		why := response.Refusal
		if why == "" {
			why = response.Error
		}
		return autoResetClaimResult{unsure: response.Unconfirmed, reason: "nothing was sent: " + why}, nil, resetReadAfter{}
	case response.Result == agentclaude.ResetResultReset:
		return autoResetClaimResult{landed: true, sent: true, reason: "Anthropic used the reset (result reset)"}, response.WindowsAfter, response.readAfter
	case response.Unconfirmed:
		return autoResetClaimResult{sent: true, unsure: true, reason: "Anthropic's answer, " + answered + " " + response.Error +
			", leaves it unknown whether the reset was used: it may have landed"}, nil, resetReadAfter{}
	}
	return autoResetClaimResult{sent: true, refused: slices.Contains(resetRefusals, response.Result), used: response.Result == agentclaude.ResetResultAlreadyUsed,
		reason: "Anthropic answered " + answered + " " + response.Error}, nil, resetReadAfter{}
}

// autoResetClaimCodex redeems a credit on account through the manual
// routes' redeemAccount, which reads usage live under the account's
// claim lock and consumes the available credit that expires soonest. At a
// reading moment the account is not yet at its limit, so the cooked rule is
// lifted there (anytime). The last check sees the exact credit and the live
// reading: a credit of a kind this daemon does not know is never redeemed;
// at a reading moment the live week must still read at least 99.5% used,
// whatever the owner's condition, since nothing else stops a redeem of a
// week that rolled; while the condition is on the live week must have under
// 1% left; and §103's gate must pass on the live reading (holdBeforeSend).
// Before the credit expires (§142) checkBeforeExpiry stands for all three.
func (s Server) autoResetClaimCodex(account accounts.Account, running *autoResetClaim, f autoResetFacts) (autoResetClaimResult, []accounts.UsageWindow, resetReadAfter) {
	ctx, cancel := context.WithTimeout(context.Background(), CodexRedeemBudget)
	defer cancel()
	sent := false
	memory := s.AccountRef.sharedAutoResets()
	approve := func(live []accounts.UsageWindow, credit accounts.RateLimitResetCredit, now time.Time) error {
		if resetType := strings.TrimSpace(credit.ResetType); resetType != "" && resetType != codexRateLimitsResetType {
			return fmt.Errorf("the credit it would spend is of a kind this daemon does not know (reset_type %s)", resetType)
		}
		readings := autoResetReadingsIn(accounts.ProviderCodex, live, now)
		if f.moment == autoResetBeforeExpiry {
			err := f.checkBeforeExpiry(readings, credit.ExpiresAt, memory.clock(), false)
			if sent = err == nil; sent {
				memory.noteClaimGoesBy(running, readings[f.next.kind.meter()], memory.clock())
			}
			return err
		}
		week, read := readings[autoResetWeek]
		if f.moment == autoResetOnAReading && (!read || (1-week.left)*100 < autoResetReadingUsed) {
			return errors.New("the live reading before the consume no longer says the week is at least 99.5% used")
		}
		if f.nearEmpty && (!read || week.left >= autoResetNearEmptyLeft) {
			return errors.New("refused by the under-1-percent condition on the live reading before the consume")
		}
		if credit.ID != f.next.id && f.worth != nil {
			// The credit that the decision went by is gone, and this one may last for weeks.
			worth := *f.worth
			worth.expires, _ = accounts.HeldReset{ExpiresAt: credit.ExpiresAt}.Expires()
			worth.window, worth.next, f.next, f.worth = nil, false, autoResetNextCredit(credit), &worth
			if d := decideAutoReset(f); d.Verdict != AutoResetWouldClaim {
				return errors.New("the credit it was decided for is no longer held, and for the next one " + d.Reason)
			}
		}
		if err := f.holdBeforeSend(readings, memory.clock()); err != nil {
			return err
		}
		sent = true
		return nil
	}
	result := s.redeemAccount(ctx, account, redeemAsk{anytime: f.moment != autoResetAtTheWall, patient: true, approve: approve, auto: running, since: f.spentSince()})
	switch {
	case result.Reset:
		credit := ""
		if result.Credit != nil {
			credit = result.Credit.ID
		}
		// Routing still holds the marks and the score that made the account
		// unroutable. Cleared whatever the read
		// after the consume got, so a turn sent again in place is not refused
		// by the daemon itself (§99); redeemAccount ended the
		// admission pause.
		if s.SchedulerRef != nil {
			s.SchedulerRef.ClearExhausted(schedulerAccountProvider(accounts.ProviderCodex), account.ID)
			s.SchedulerRef.SetUpdatedAt(time.Time{})
		}
		s.AccountRef.InvalidateUsageStatusCache()
		reason := "the credit " + credit + " was redeemed"
		if result.FoundUsed {
			reason = "OpenAI's answer got lost, and the account's credits show that " + credit + " is used"
		}
		return autoResetClaimResult{landed: true, sent: true, reason: reason}, result.WindowsAfter, result.readAfter
	case sent && result.usedNothing:
		return autoResetClaimResult{sent: true, refused: true, reason: "the consume was refused (" + result.Error + "), so no credit was used"}, nil, resetReadAfter{}
	case sent:
		return autoResetClaimResult{sent: true, unsure: true, reason: "the consume did not come back as a redeem (" + result.Error + "); it may have landed"}, nil, resetReadAfter{}
	}
	return autoResetClaimResult{unsure: result.Unconfirmed, reason: "nothing was sent: " + result.Error}, nil, resetReadAfter{}
}

// noteClaimGoesBy keeps the reading that claim goes by before the expiry in its
// record (backUsedAfter), which is on disk before the claim is sent: the last
// usage row, which the record began with, may have none.
func (m *autoResets) noteClaimGoesBy(claim *autoResetClaim, reading autoResetReading, now time.Time) {
	m.mu.Lock()
	claim.latch.BackUsed = backUsedAfter(reading, now)
	m.mu.Unlock()
}

// autoResetLatchPath is where the latch of key is kept, or "" with no state
// directory.
func (s Server) autoResetLatchPath(key string) string {
	if strings.TrimSpace(s.AutoResetStateDir) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(s.AutoResetStateDir, "auto-reset", hex.EncodeToString(sum[:8])+".json")
}

func (s Server) saveAutoResetLatch(key string, latch autoResetLatch) {
	path := s.autoResetLatchPath(key)
	if path == "" {
		return
	}
	body, err := json.Marshal(latch)
	if err == nil {
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			err = fsutil.WriteFileAtomic(path, body, 0o600)
		}
	}
	if err != nil && s.Logger != nil {
		s.Logger.Warn("auto reset: could not keep the claim's record for the next worker", "path", path, "error", err)
	}
}

func (s Server) loadAutoResetLatch(key string) (autoResetLatch, bool) {
	path := s.autoResetLatchPath(key)
	if path == "" {
		return autoResetLatch{}, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return autoResetLatch{}, false
	}
	var latch autoResetLatch
	body, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(body, &latch)
	}
	if err != nil {
		// A claim was made when the file was written, and how it went can't be
		// told. So it holds the next one as a claim without an answer does.
		slog.Error("the record of an account's last automatic claim cannot be read, so the next one waits until a reading shows its week back", "do", "if no claim was made at that time, delete the file", "error", err, "path", path, "written", info.ModTime())
		return autoResetLatch{StartedAt: info.ModTime().UTC(), Finished: true, Sent: true, Meters: []autoResetMeter{autoResetWeek}}, true
	}
	return latch, true
}

// autoResetWaitsInPlace reports a turn that may wait for an automatic claim
// on its account: real mode, on a daemon that holds its credentials itself
// and is not draining, for a client still waiting, and not a turn a peer
// forwarded. Nothing of it has reached the client: the retry transport
// answers only once it is done.
func (t usageLimitRetryTransport) autoResetWaitsInPlace(req *http.Request) bool {
	if mode, _ := AutoReset(); mode != AutoResetReal || t.server == nil || t.peerForwarded {
		return false
	}
	return t.server.AccountRef != nil && t.server.CredentialBroker == nil && !t.server.Lifecycle.Draining() && req.Context().Err() == nil
}
