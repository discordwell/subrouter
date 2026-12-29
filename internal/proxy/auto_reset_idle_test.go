package proxy

import (
	"context"
	"errors"
	"net/http"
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

// One claim at a time gives a pool its week back only while each of them ends. The record of a
// claim whose worker died says for good that it runs, and a Codex claim gives no Claude chat
// room: neither keeps a chat from the reset of its account.
func TestOnlyAClaimThatCanStillEndHoldsBackTheNext(t *testing.T) {
	for _, c := range []struct {
		name  string
		of    accounts.Account
		began time.Duration
		want  int // resets used
	}{
		{"another worker claims since a minute", accounts.Account{ID: "other", Provider: accounts.ProviderClaude}, time.Minute, 0},
		{"its worker died four minutes ago", accounts.Account{ID: "other", Provider: accounts.ProviderClaude}, 4 * time.Minute, 1},
		{"a Codex claim runs", accounts.Account{ID: spareCodex, Provider: accounts.ProviderCodex}, 10 * time.Second, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			setAutoResetForTest(t, AutoResetReal, true)
			setAutoResetWorthForTest(t, true)
			f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{"held": {week: 95, grants: []bool{false}}, "other": {week: 100}})
			d := f.daemon(t, t.TempDir())
			f.set("held", func(p *claudeClaimProfile) { p.week = 100 })
			ref := d.server.AccountRef
			codex, _ := proxyStoredOAuthAccount(spareCodex, "spare", time.Now().Add(time.Hour)).Account("")
			ref.replace(codex)
			ref.client = &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.HasPrefix(req.Header.Get("Authorization"), "Bearer tok-") {
					return f.anthropic(req)
				}
				return nil, errors.New("OpenAI is not asked here")
			})}
			d.server.saveAutoResetLatch(autoResetKey(c.of), autoResetLatch{Provider: c.of.Provider, Account: c.of.ID, Sent: true,
				Meters: []autoResetMeter{autoResetWeek}, StartedAt: time.Now().Add(-c.began)})
			d.pinSession("conversation", "held")
			answer := d.turn("conversation", opusModel)
			if claims, _ := f.counts(); claims != c.want || (answer.status == http.StatusOK) != (c.want == 1) {
				t.Errorf("%d resets used, want %d; the turn got %d %.200s", claims, c.want, answer.status, answer.body)
			}
		})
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
