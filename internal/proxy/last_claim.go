package proxy

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// PATCHES §170.4: an account's record (autoResetLatch) is that of its last claim,
// by hand too, and names the request that went out. The answer to a claim can get
// lost. The next claim on the account, whoever asks for it, then finds the record
// under the account's claim lock and asks a reading first: the reset is used, or
// the same request goes out again, or nothing does.

// claimShownWithin is how long a page may go on showing a reset that a claim used.
// A reading asked for sooner after the claim does not prove that it is unused. It
// is no longer than autoResetClaimFloor, so five more tries fit in the last hour.
const claimShownWithin = 10 * time.Minute

// claimFate is what a reading after a claim says became of its reset.
type claimFate int

const (
	claimFateUnknown claimFate = iota
	claimUsed
	claimUnused
)

// resetListing is what one reading says about the reset that a claim asked for.
type resetListing struct {
	// known is a reading that carried the account's resets. left and total are the
	// reset's own counts, 0 when it is not listed.
	known       bool
	left, total int
	// back is that the meters which the claim gives back read back.
	back bool
	// asked is when the reading was asked for, by the daemon's clock.
	asked time.Time
}

// sentAt is when the claim's last request went out. A record from before §170.4
// knows only when the claim began.
func (l autoResetLatch) sentAt() time.Time {
	if l.SentAt.IsZero() {
		return l.StartedAt
	}
	return l.SentAt
}

// open is a claim of which nobody knows whether it used its reset, while that
// reset has not ended.
func (l autoResetLatch) open(now time.Time) bool {
	return l.unsettled() && !l.Refused && !l.Landed && !l.ended(now)
}

func (l autoResetLatch) ended(now time.Time) bool {
	expires, dated := accounts.HeldReset{ExpiresAt: l.ExpiresAt}.Expires()
	return dated && !now.Before(expires)
}

// unanswered is a claim whose answer got lost and that nobody has found out about
// since. A meter that reads back settles it, and says nothing about its request.
func (l autoResetLatch) unanswered() bool {
	return l.Request != "" && !l.Refused && !l.Landed
}

// asksFor reports next as the very reset that the claim asked for: a provider may
// give out another one under the same name, with another end.
func (l autoResetLatch) asksFor(id, expiresAt string) bool {
	was, _ := accounts.HeldReset{ExpiresAt: l.ExpiresAt}.Expires()
	is, _ := accounts.HeldReset{ExpiresAt: expiresAt}.Expires()
	return l.Reset == id && was.Sub(is).Abs() < time.Minute
}

// stillShown is a page that lists next though the claim used it.
func (l autoResetLatch) stillShown(next autoResetNext) bool {
	return l.Landed && next.left >= max(l.Left, 1) && l.asksFor(next.id, next.expiresAt)
}

// fate judges the claim on a reading. A reset that is listed with fewer uses than
// before, or not at all, was used. When the answer has no resets in it, as after a
// claim of 2026-11-23 for an hour, a meter that reads back says the same. One that
// is still listed with the same count was not used, once claimShownWithin is over.
func (l autoResetLatch) fate(r resetListing) claimFate {
	switch {
	case r.asked.Before(l.sentAt()) || l.ended(r.asked):
		return claimFateUnknown
	case r.known && r.left < max(l.Left, 1), !r.known && r.back:
		return claimUsed
	case r.known && r.asked.Sub(l.sentAt()) >= claimShownWithin && (r.left == l.Left || l.Left == 0 && r.left == r.total):
		return claimUnused
	}
	return claimFateUnknown
}

// clockSlack is how far a week of OpenAI's may seem to begin before the claim that
// began it, since two clocks differ.
const clockSlack = time.Hour

// showsOldWeek reports a usage page asked for at asked that still shows the week which
// the claim ended: within claimShownWithin of the claim, spent, and rolling before a
// week that began with the claim would. A claim that keeps the roll has no such page.
func (l autoResetLatch) showsOldWeek(windows []accounts.UsageWindow, asked time.Time) bool {
	restarts, _ := autoResetKind(l.Kind).restartsClock().Restarts()
	week, read := autoResetReadingsIn(l.Provider, windows, asked)[autoResetWeek]
	return l.Landed && restarts && read && 1-week.left >= autoResetExpiryGain && !week.roll.IsZero() &&
		asked.Sub(l.sentAt()) < claimShownWithin && week.roll.Before(l.sentAt().Add(cmp.Or(week.length, usageMeterLength)-clockSlack))
}

// pageBeforeClaim is the error of a usage page of account, asked for at, that is no
// reading, since it still shows the week that the account's last claim ended.
func (m *autoResets) pageBeforeClaim(account accounts.Account, windows []accounts.UsageWindow, at time.Time) error {
	asked := m.askedAt(at)
	m.mu.Lock()
	last := m.latches[autoResetKey(account)]
	m.mu.Unlock()
	if !last.showsOldWeek(windows, asked) {
		return nil
	}
	return fmt.Errorf("a reset of this account was used %s ago, and OpenAI's page still shows the week before it", asked.Sub(last.sentAt()).Round(time.Second))
}

// claimLanded notes that the account's last claim used its reset, before anything is
// read after it.
func (m *autoResets) claimLanded(key string) autoResetLatch {
	m.mu.Lock()
	defer m.mu.Unlock()
	latch := m.latches[key]
	latch.Landed = true
	m.latches[key] = latch
	return latch
}

// sameReset is that the claim's own request may go out again before a reading can
// prove the reset unused: it names a reset that is listed with one use, so it takes
// that one or none. Only somebody who asks again by hand gets that (§46.7).
func (l autoResetLatch) sameReset(r resetListing) bool {
	return r.known && r.left == 1 && l.Left == 1 && !l.ended(r.asked)
}

// LostClaim is a claim whose answer got lost, in what a claim is answered. The next
// claim on the account asks what became of it, and sends the same request or none.
type LostClaim struct {
	At time.Time `json:"at"`
	// Kind is what its reset gives back, as the last decision names it.
	Kind string `json:"kind,omitempty"`
	// Before is one that an earlier call sent, and Automatic one that the daemon
	// sent by itself.
	Before    bool `json:"before,omitempty"`
	Automatic bool `json:"automatic,omitempty"`
	// Why is why nobody knows yet, when a reading after it does not tell.
	Why string `json:"why,omitempty"`
}

func (l autoResetLatch) lost(before bool) *LostClaim {
	return &LostClaim{At: l.sentAt().UTC(), Kind: l.Kind, Before: before, Automatic: !l.ByHand}
}

// claimBefore is the account's last claim when the next one has to ask what became
// of it: one that is still open, or, for a claim by hand (auto nil), one by hand
// whose outcome was never told, or, for an automatic one, one for the same reset
// that was never answered. The caller holds the account's claim lock.
func (s Server) claimBefore(key string, auto *autoResetClaim) (autoResetLatch, bool) {
	last := s.autoResetLatchNow(key, nil)
	open := last.open(s.AccountRef.sharedAutoResets().clock())
	if auto != nil {
		return last, !last.StartedAt.Equal(auto.latch.StartedAt) && (open || last.unanswered() && last.asksFor(auto.latch.Reset, auto.latch.ExpiresAt))
	}
	return last, last.Request != "" && (open || last.Untold)
}

// SeenReset is what somebody saw of an account when he asked for a reset by hand:
// the figures of the row that his command read (§170.6).
type SeenReset struct {
	Windows []accounts.UsageWindow `json:"windows,omitempty"`
	// Left is how many resets the account held.
	Left *int `json:"left,omitempty"`
}

// seenFall is the least by which a meter has to fall to be another one than he saw,
// as a share of it. Less is a difference between two sources of one figure.
const seenFall = 0.05

// changed is what is no longer as he saw it: a meter that a reset gives back fell,
// or the account holds fewer resets. "" when he asks for what is there.
func (seen *SeenReset) changed(provider accounts.Provider, windows []accounts.UsageWindow, left *int) string {
	if seen == nil {
		return ""
	}
	now := time.Now()
	was, is := autoResetReadingsIn(provider, seen.Windows, now), autoResetReadingsIn(provider, windows, now)
	var what []string
	for _, meter := range []autoResetMeter{autoResetWeek, autoResetFable} {
		before, seen := was[meter]
		after, read := is[meter]
		if seen && read && after.left-before.left > seenFall {
			what = append(what, fmt.Sprintf("%s read %.0f%% used and reads %.0f%% now", meter.words(), (1-before.left)*100, (1-after.left)*100))
		}
	}
	if seen.Left != nil && left != nil && *left < *seen.Left {
		what = append(what, fmt.Sprintf("it held %d of its resets and holds %d now", *seen.Left, *left))
	}
	return strings.Join(what, ", and ")
}

// notAsSeen says why a claim by hand uses nothing: his turn came, and the reset or
// the week that he meant is another one (changed). last is the account's record. The
// next command reads the account anew.
func (s Server) notAsSeen(account accounts.Account, last autoResetLatch, changed string) string {
	s.AccountRef.forgetUsageWindows(account)
	s.AccountRef.InvalidateUsageStatusCache()
	if last.Landed {
		changed += "; its last reset was claimed at " + rfc3339(last.sentAt())
		if !last.ByHand {
			changed += " by the daemon itself"
		}
	}
	return "the account is not as you saw it: " + changed + ". No reset was used. Ask again to use the next one"
}

const (
	claimWaitsMessage  = "saved resets: a claim waits for a page of its provider, which is slow"
	claimGoesOnMessage = "saved resets: the page has come, and the claim goes on"
	claimGaveUpMessage = "saved resets: the claim that waited for the page is given up, and nothing was sent"
)

const (
	// claimWaitSaid is how long a claim waits for a page of its provider before somebody is told, and claimWaitAgain
	// how long nobody is told again of an account whose claims are all given up.
	claimWaitSaid  = 10 * time.Second
	claimWaitAgain = time.Hour
)

// claimWait is what waits for a page to claim a reset of one account: a turn at the wall for each chat, and the claim.
type claimWait struct {
	since time.Time
	count int
	told  *time.Timer
	said  bool
}

// claimWaits has the log name an account whose claim waits for a page of its provider for longer than claimWaitSaid, and
// say when that is over, which is when over is called first: the claim goes on, or ends unsent for the reason that over
// is given. reset is the one that it is about to use, "" for the account's next one. A look that sends nothing in the end (dry) is no claim.
func (s Server) claimWaits(dry bool, account accounts.Account, reset string) (over func(why string)) {
	if dry {
		return func(string) {}
	}
	memory, key := s.AccountRef.sharedAutoResets(), autoResetKey(account)
	fields := func(since time.Time) []any {
		return []any{"account", autoResetLabel(s.autoResetRow(account), cmp.Or(account.Label, account.ID)), "provider", string(accountProviderOrCodex(account)),
			"reset", cmp.Or(reset, "the next one"), "waited", time.Since(since).Round(time.Second).String()}
	}
	memory.mu.Lock()
	defer memory.mu.Unlock()
	wait := memory.waits[key]
	if wait == nil {
		wait = &claimWait{since: time.Now()}
		wait.told = time.AfterFunc(claimWaitSaid, func() {
			memory.mu.Lock()
			line, now := key+"\x00waits", memory.now()
			if last, before := memory.lines[line]; !before || now.Sub(last) >= claimWaitAgain {
				wait.said, memory.lines[line] = true, now
			}
			if d := memory.last[key]; memory.running[key] != nil { // for sr status
				d.Reason += "; it waits for a slow page of its provider since " + rfc3339(now.Add(-claimWaitSaid))
				memory.last[key] = d
			}
			said := wait.said
			memory.mu.Unlock()
			if said && s.Logger != nil {
				s.Logger.Warn(claimWaitsMessage, fields(wait.since)...)
			}
		})
		memory.waits[key] = wait
	}
	wait.count++
	called := false
	return func(why string) {
		if called {
			return
		}
		called = true
		memory.mu.Lock()
		wait.count--
		last, said := wait.count == 0, wait.said
		if last {
			delete(memory.waits, key)
		}
		memory.mu.Unlock()
		switch {
		case !last || wait.told.Stop() || s.Logger == nil:
		case why == "":
			s.Logger.Warn(claimGoesOnMessage, fields(wait.since)...)
		case said:
			s.Logger.Warn(claimGaveUpMessage, append(fields(wait.since), "reason", why)...)
		}
	}
}

// claimRequest is one request for a reset, just before it goes out.
type claimRequest struct {
	id           string
	organization string
	kind         autoResetKind
	reset        string
	expiresAt    string
	left         int
	// backUsed is how used the claim's meters may read and count as back.
	backUsed float64
}

// claimGoesOut puts request on the account's record, in memory and on disk, before
// it is sent: whoever comes next, here or in another worker, finds it there.
func (s Server) claimGoesOut(account accounts.Account, auto *autoResetClaim, request claimRequest) {
	s.AccountRef.outdatePages(account)
	key, memory := autoResetKey(account), s.AccountRef.sharedAutoResets()
	memory.mu.Lock()
	latch := autoResetLatch{Provider: accountProviderOrCodex(account), Account: account.ID, Kind: string(request.kind), Reset: request.reset,
		ExpiresAt: request.expiresAt, Meters: []autoResetMeter{request.kind.meter()}, StartedAt: memory.now(), BackUsed: request.backUsed,
		ByHand: true, Untold: true}
	if auto != nil {
		// Sent again for somebody who has not heard yet: he is still told.
		last := memory.latches[key]
		latch = auto.latch
		latch.Untold = latch.Untold || last.Untold && last.Request == request.id
	}
	latch.Sent, latch.SentAt = true, memory.now()
	latch.Request, latch.Organization, latch.Left = request.id, request.organization, request.left
	if auto != nil {
		auto.latch = latch
	}
	memory.latches[key] = latch
	memory.mu.Unlock()
	s.saveAutoResetLatch(key, latch)
}

// claimAnswer is what became of a claim by hand.
type claimAnswer struct {
	// landed is that the reset is used, refused that this request used nothing, and
	// lost that nobody will ever know. With none of them somebody still may.
	landed, refused, lost bool
	outcome               string
	// told is that whoever asked is there to hear it.
	told bool
	// after are the meters that the reading after a landed claim got, and read how
	// it went.
	after []accounts.UsageWindow
	read  resetReadAfter
}

// claimEnds puts the answer to a claim by hand on record latch. The daemon's own
// claims end in finishAutoResetClaim. A build from before §170.4 holds its claims
// back over a record that says sent, so one by hand that used nothing does not.
func (s Server) claimEnds(key string, latch autoResetLatch, answer claimAnswer) {
	latch.Finished, latch.Landed, latch.Refused, latch.Outcome = true, answer.landed, answer.refused, answer.outcome
	latch.Sent = latch.Sent && !(latch.ByHand && answer.refused)
	latch.Untold = !answer.told || !answer.landed && !answer.refused && !answer.lost
	memory := s.AccountRef.sharedAutoResets()
	memory.mu.Lock()
	if answer.landed {
		if after, _ := autoResetAfterOf(latch.Provider, latch.Meters, latch.backUsed(), answer.after, answer.read); after == autoResetAfterBack {
			latch.BackAt = memory.now()
		}
	}
	memory.latches[key] = latch
	memory.mu.Unlock()
	s.saveAutoResetLatch(key, latch)
}

// askedAt is when a reading of at was asked for, by the clock that claims go by.
func (m *autoResets) askedAt(at time.Time) time.Time {
	return m.clock().Add(-time.Since(at))
}

// claudeListing is what a reading of the block says about l's reset.
func (l autoResetLatch) claudeListing(memory *autoResets, state claudeResetState) resetListing {
	listing := resetListing{asked: memory.askedAt(state.at)}
	if status := state.status; status != nil && !agentclaude.ResetStatusUnread(status) {
		for _, grant := range status.Grants {
			if grant.ID == l.Reset {
				listing.known, listing.left, listing.total = true, grant.ResetsLeft, grant.ResetsTotal
			}
		}
		// An account that may not claim now need not be shown its resets.
		listing.known = listing.known || status.Eligible || len(status.Grants) > 0 || status.IneligibleReason == "no_grant"
	}
	listing.back = l.metersBack(accounts.ProviderClaude, state.windows, listing.asked)
	return listing
}

// codexListing is the same for a list of credits, and the usage read before it.
func (l autoResetLatch) codexListing(credits []accounts.RateLimitResetCredit, windows []accounts.UsageWindow, asked time.Time) (resetListing, accounts.RateLimitResetCredit) {
	listing := resetListing{known: true, asked: asked, back: l.metersBack(accounts.ProviderCodex, windows, asked)}
	for _, credit := range credits {
		if credit.ID == l.Reset {
			if listing.total = 1; credit.Status == "" || credit.Status == "available" {
				listing.left = 1
			}
			return listing, credit
		}
	}
	return listing, accounts.RateLimitResetCredit{ID: l.Reset}
}

func (l autoResetLatch) metersBack(provider accounts.Provider, windows []accounts.UsageWindow, asked time.Time) bool {
	_, back := autoResetMetersBack(l.Meters, l.backUsed(), autoResetReadingsIn(provider, windows, asked), l.sentAt())
	return back
}

// notKnown says why nothing was sent after l.
func (l autoResetLatch) notKnown(why string) string {
	return fmt.Sprintf("it is not known whether the claim of %s used its reset: %s. Nothing was sent", rfc3339(l.sentAt()), why)
}

// stillListed is why a reading that lists the reset proves nothing yet.
func stillListed(page string) string {
	return page + " still lists it, but may do so for " + shortDuration(claimShownWithin) + " after a claim"
}

const endedSince = "that reset has ended since. The next claim takes the account's next one"

// releaseAfterReset makes routing see a reset at once: the exhaustion marks and
// the admission pause that the limit left are dropped, and so is what was read of
// the account's usage before it.
func (s Server) releaseAfterReset(account accounts.Account) {
	provider := schedulerAccountProvider(accountProviderOrCodex(account))
	if s.SchedulerRef != nil {
		s.SchedulerRef.ClearExhausted(provider, account.ID)
		s.SchedulerRef.SetUpdatedAt(time.Time{})
	}
	s.admissionGate().clearAccount(provider, account.ID)
	s.AccountRef.forgetUsageWindows(account)
	s.AccountRef.InvalidateUsageStatusCache()
}

// claudeKind is the automatic claims' name for what a grant gives back.
func claudeKind(grant agentclaude.ResetGrant) autoResetKind {
	switch grant.Kind() {
	case agentclaude.ResetKindWeek:
		return autoResetKindWeek
	case agentclaude.ResetKindFable:
		return autoResetKindFable
	}
	return autoResetKindUnknown
}

// backUsedOf is backUsedAfter for a claim of kind that goes by windows.
func backUsedOf(provider accounts.Provider, kind autoResetKind, windows []accounts.UsageWindow, now time.Time) float64 {
	return backUsedAfter(autoResetReadingsIn(provider, windows, now)[kind.meter()], now)
}
