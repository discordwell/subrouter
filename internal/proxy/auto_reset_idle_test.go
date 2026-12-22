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
	f.server.autoResetPass(context.Background())
	settle(t, f.server)
	decision := f.decision(heldCodex)
	if consumes, _ := f.counts(); consumes != 1 || decision.Verdict != AutoResetClaimed {
		t.Fatalf("%d credits redeemed, last decision %+v; want the credit redeemed", consumes, decision)
	}
	if want := "no session is on the account, and the pool needs its saved resets on the Codex week (the 24-hour pressure is 2.10"; !strings.Contains(decision.Reason, want) {
		t.Fatalf("the reason does not say %q: %s", want, decision.Reason)
	}
}

