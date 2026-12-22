package proxy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// PATCHES §157: the pool's need asks for the saved reset of an empty account
// that no session is on. No test sends a request to a real provider.

// emptyCodex is a Codex account at its week's limit with toRoll to its roll and
// one credit that expires in expires.
func emptyCodex(credit string, toRoll, expires time.Duration) *codexClaimAccount {
	return &codexClaimAccount{used: 100, resetAfter: int64(toRoll / time.Second),
		credits: []accounts.RateLimitResetCredit{autoResetTestCredit(credit, expires)}}
}

// codexPoolAt is a real-mode daemon with every rule on over held and a spare
// account at 21% used, in a pool at pressure on the Codex week.
func codexPoolAt(t *testing.T, pressure float64, held map[string]*codexClaimAccount) *codexClaimFake {
	t.Helper()
	setAutoResetForTest(t, AutoResetReal, true)
	setAutoResetWorthForTest(t, true)
	held[spareCodex] = &codexClaimAccount{used: 21}
	f := newCodexClaimFake(t, held)
	now := time.Now().Add(-100 * time.Hour).Truncate(time.Second)
	history := burnHistory(t, now)
	seedSeries(history, accounts.Account{ID: spareCodex, Provider: accounts.ProviderCodex}, now, 49*time.Hour, 0,
		codexRising(line(0.10, pressure, 49*time.Hour), func(time.Duration) time.Time { return now.Add(3 * burnDay) }))
	f.server.AccountRef.SetUsageHistory(history)
	memory := f.server.AccountRef.sharedHeldResets()
	f.server.readCodexResetExpiries(context.Background(), memory, time.Now())
	memory.reads.Wait()
	return f
}

// sweep reads every account again and runs one background pass, with every
// automatic claim so far ago longer in the past.
func (f *codexClaimFake) sweep(ago time.Duration) {
	f.t.Helper()
	memory := f.server.AccountRef.sharedAutoResets()
	memory.mu.Lock()
	for key, latch := range memory.latches {
		latch.StartedAt = latch.StartedAt.Add(-ago)
		memory.latches[key] = latch
	}
	memory.mu.Unlock()
	f.measure()
	f.server.autoResetPass(context.Background())
	settle(f.t, f.server)
}

func (f *codexClaimFake) wantConsumes(when string, want int) {
	f.t.Helper()
	if consumes, _ := f.counts(); consumes != want {
		f.t.Fatalf("%s: %d credits redeemed, want %d", when, consumes, want)
	}
}

// The fault of 2026-12-22, 04:36Z: a Codex account with its week spent, 113
// hours to its roll and a credit good for 97, in a pool at pressure 2.1, read
// "no demand" because no session is ever placed on an empty account.
func TestAnEmptyAccountNoSessionIsOnIsClaimedWhenThePoolNeedsIt(t *testing.T) {
	f := codexPoolAt(t, 2.1, map[string]*codexClaimAccount{heldCodex: emptyCodex("credit", 113*time.Hour, 97*time.Hour)})
	f.passAt(0)
	decision := f.decision(heldCodex)
	if consumes, _ := f.counts(); consumes != 1 || decision.Verdict != AutoResetClaimed {
		t.Fatalf("%d credits redeemed, last decision %+v; want the credit redeemed", consumes, decision)
	}
	if want := "no session is on the account, and the pool needs its saved resets on the Codex week (the 24-hour pressure is 2.10"; !strings.Contains(decision.Reason, want) {
		t.Fatalf("the reason does not say %q: %s", want, decision.Reason)
	}
}

// A pool that does not need its resets leaves one on an empty account until the
// last hour before it expires, though it is in its last chance: it expires
// before the roll.
func TestAPoolWithNoDemandClaimsNothingBeforeTheLastHour(t *testing.T) {
	f := codexPoolAt(t, 0.5, map[string]*codexClaimAccount{heldCodex: emptyCodex("credit", 113*time.Hour, 2*time.Hour)})
	f.sweep(0)
	f.wantConsumes("two hours before the expiry", 0)
	if decision := f.decision(heldCodex); decision.Verdict != AutoResetHeldBack || decision.Rule == nil || decision.Rule.DecidedBy != AutoResetByNeed {
		t.Fatalf("last decision %+v, want it held back by the pool's need", decision)
	}
	f.passAt(61 * time.Minute)
	f.wantConsumes("59 minutes before the expiry", 1)
}

// Several empty accounts are claimed one at a time: the next waits until the
// last one claimed has taken work, so a pool whose work has stopped spends one
// reset and keeps the rest. The last hour takes what is left, whatever the load.
func TestEmptyAccountsAreClaimedOneAtATime(t *testing.T) {
	held := map[string]*codexClaimAccount{}
	empties := []string{"one@example.com", "two@example.com", "three@example.com"}
	for _, id := range empties {
		held[id] = emptyCodex("credit-"+id, 113*time.Hour, 97*time.Hour)
	}
	f := codexPoolAt(t, 2.1, held)
	claimed := func() (fresh, waiting string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, id := range empties {
			switch f.accounts[id].used {
			case 0:
				fresh = id
			case 100:
				waiting = id
			}
		}
		return fresh, waiting
	}
	f.sweep(0)
	f.wantConsumes("the first pass", 1)
	f.sweep(0)
	f.sweep(time.Hour)
	f.wantConsumes("an hour later, with the claimed week unused", 1)
	fresh, waiting := claimed()
	if decision := f.decision(waiting); decision.Verdict != AutoResetHeldBack || decision.Rule == nil ||
		decision.Rule.DecidedBy != AutoResetByOneAtATime || !strings.Contains(decision.Reason, fresh+" has all of the week left") {
		t.Fatalf("last decision %+v, want it to wait for %s", decision, fresh)
	}
	f.set(fresh, func(a *codexClaimAccount) { a.used = 3 })
	f.sweep(0)
	f.wantConsumes("once the first has taken work", 2)
	f.passAt(96*time.Hour + 30*time.Minute)
	f.wantConsumes("in the last hour, with the second week unused", 3)
}

// A claim whose account has no reading yet keeps the next one waiting too.
func TestNoSecondEmptyAccountIsClaimedInTheTenMinutesAfterAClaim(t *testing.T) {
	f := codexPoolAt(t, 2.1, map[string]*codexClaimAccount{
		"one@example.com": emptyCodex("first", 113*time.Hour, 97*time.Hour),
		"two@example.com": emptyCodex("second", 113*time.Hour, 97*time.Hour),
	})
	f.sweep(0)
	f.set("one@example.com", func(a *codexClaimAccount) { a.used = max(a.used, 3) })
	f.set("two@example.com", func(a *codexClaimAccount) { a.used = max(a.used, 3) })
	f.sweep(9 * time.Minute)
	f.wantConsumes("nine minutes after the first claim", 1)
	f.sweep(2 * time.Minute)
	f.wantConsumes("eleven minutes after it", 2)
}

// A claim that sent nothing is tried again every ten minutes, so it keeps no
// other account waiting.
func TestAClaimThatSentNothingKeepsNoOtherWaiting(t *testing.T) {
	for _, c := range []struct {
		name string
		last autoResetLatch
		want int
	}{
		{"sent nothing", autoResetLatch{Finished: true}, 1},
		{"sent", autoResetLatch{Finished: true, Sent: true}, 0},
		{"still runs", autoResetLatch{}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := codexPoolAt(t, 2.1, map[string]*codexClaimAccount{heldCodex: emptyCodex("credit", 113*time.Hour, 97*time.Hour)})
			memory := f.server.AccountRef.sharedAutoResets()
			c.last.StartedAt = time.Now().Add(-time.Minute)
			memory.latches[autoResetKey(accounts.Account{ID: spareCodex, Provider: accounts.ProviderCodex})] = c.last
			f.passAt(0)
			f.wantConsumes("a minute after the claim on the other account", c.want)
		})
	}
}

// An unused week on a peer goes first as well.
func TestAnUnusedWeekOnAPeerGoesFirst(t *testing.T) {
	_, box := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"on-the-box": {}})
	fake, laptop := expiryDaemon(t, AutoResetReal, map[string]*claudeClaimProfile{"empty": {week: 100, grants: []bool{false}, roll: 4 * burnDay}})
	laptop.server.AccountRef.SetUsageHistory(claudeWeekBurns(t, map[string]float64{"empty": 1.4}))
	laptop.server.RemotePool = NewRemotePool(box.proxy.URL, "", "")
	laptop.passAt(0)
	fake.wantClaims("with a whole week unused on the box", 0)
	if decision := laptop.decision("empty"); !strings.Contains(decision.Reason, "on-the-box has all of the week left") {
		t.Fatalf("last decision %+v, want it to wait for the box's account", decision)
	}
}

// What the pool's need decides for an account no session is on, on facts. The
// figures of the first two are the live pool's of 2026-12-22, 04:38Z.
func TestThePoolAsksForAnIdleAccountsReset(t *testing.T) {
	const ahead = "other has all of the week left"
	for _, c := range []struct {
		name            string
		kind            autoResetKind
		toRoll, expires time.Duration
		pool            float64
		ahead           string
		window          bool
		want            AutoResetVerdict
		by              AutoResetRuleStep
	}{
		{name: "a credit that expires before the roll", kind: autoResetKindCodexCredit, toRoll: 113 * time.Hour, expires: 97 * time.Hour,
			pool: 1.7, want: AutoResetWouldClaim, by: AutoResetByLastChance},
		{name: "four hours to the roll and 71 after it", kind: autoResetKindWeek, toRoll: 4 * time.Hour, expires: 75 * time.Hour,
			pool: 1.3, want: AutoResetHeldBack, by: AutoResetByRollGate},
		{name: "no need, in its last chance", kind: autoResetKindWeek, toRoll: 90 * time.Hour, expires: 75 * time.Hour,
			pool: 0.7, want: AutoResetHeldBack, by: AutoResetByNeed},
		{name: "no need, inside its expiry window", kind: autoResetKindCodexCredit, toRoll: 90 * time.Hour, expires: 20 * time.Hour, window: true,
			pool: 0.7, want: AutoResetHeldBack, by: AutoResetByNeed},
		{name: "need not known", kind: autoResetKindWeek, toRoll: 90 * time.Hour, expires: 75 * time.Hour,
			want: AutoResetNoClaim, by: AutoResetByNeed},
		{name: "a reset good for months", kind: autoResetKindWeek, toRoll: 90 * time.Hour, expires: 60 * burnDay,
			pool: 1.3, want: AutoResetWouldClaim, by: AutoResetByValue},
		{name: "another account first", kind: autoResetKindWeek, toRoll: 90 * time.Hour, expires: 75 * time.Hour,
			pool: 1.3, ahead: ahead, want: AutoResetHeldBack, by: AutoResetByOneAtATime},
		// A Claude claim keeps the roll, and a whole week takes a day to spend.
		{name: "another account first, a day before the roll", kind: autoResetKindWeek, toRoll: 23 * time.Hour, expires: 20 * time.Hour,
			pool: 1.3, ahead: ahead, want: AutoResetWouldClaim, by: AutoResetByLastChance},
	} {
		f := worthFixture{kind: c.kind, toRoll: c.toRoll, expires: c.expires, pool: c.pool, window: c.window}.facts(true)
		f.demand, f.poolAsks = false, true
		f.worth.idle, f.worth.ahead = true, c.ahead
		if d := decideAutoReset(f); d.Verdict != c.want || d.Rule == nil || d.Rule.DecidedBy != c.by {
			t.Errorf("%s: %s, rule %+v; want %s by %s: %s", c.name, d.Verdict, d.Rule, c.want, c.by, d.Reason)
		}
	}
}

// An account at its five-hour limit with week left is not empty: no reading
// moment comes, whatever the pool needs. The figures are the live pool's.
func TestAFiveHourLimitAloneIsNoMomentForAClaim(t *testing.T) {
	readings := autoResetReadingsIn(accounts.ProviderCodex, []accounts.UsageWindow{
		{Name: "primary", UsedPercent: 100, LimitWindowSeconds: 18000, ResetAfterSeconds: 9000},
		{Name: "secondary", UsedPercent: 58, LimitWindowSeconds: 604800, ResetAfterSeconds: 408000},
	}, time.Now())
	if meter, spent := autoResetSpentMeter(accounts.ProviderCodex, readings); spent {
		t.Fatalf("%s reads spent, want no moment", meter.words())
	}
}
