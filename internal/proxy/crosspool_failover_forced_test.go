package proxy

// Review fix-up (2026-09-28): a FORCED switch inside local failover, and a
// transient 5xx on a held targeted turn. Real laptop against real box
// (crosspool_e2e_test.go helpers), PATCHES §31.

import (
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/selectacct"
)

// A chat that has to leave its account here (P8) goes to the best place over all pools, and the
// next account here stays in the choice. After a no of a box that has it before a worse one of
// the box, and the chat is held on no box.
func TestCrossPoolForcedFailoverRefusalRecomputesOverLocalToo(t *testing.T) {
	now := time.Now()
	burn := e2eUsage(now, 10, 150*time.Minute, 96, 16*time.Hour)
	for name, c := range map[string]struct {
		box  map[string]string
		asks int // how often the box is asked to take it
	}{
		"nothing else of the box can take it": {map[string]string{"a-burn": burn, "chip-1": e2eUsage(now, 100, 2*time.Hour, 50, 100*time.Hour), "chip-3": e2eUsage(now, 80, 4*time.Hour, 24, 120*time.Hour)}, 1},
		"what else the box has is worse":      {map[string]string{"a-burn": burn, "b7d": e2eUsage(now, 0, 4*time.Hour, 0, 167*time.Hour)}, 1},
		"all that the box has is worse":       {map[string]string{"b7d": e2eUsage(now, 0, 4*time.Hour, 0, 167*time.Hour)}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			box := newE2EBox(t, c.box)
			laptop := newE2ELaptop(t, map[string]string{"fourteen": e2eUsage(now, 0, 4*time.Hour, 0, 120*time.Hour), "fifteen": e2eUsage(now, 0, 4*time.Hour, 50, 150*time.Hour)}, box.newPool())
			pool := laptop.server.firstPeer()
			endBusy := func() {}
			if c.asks > 0 {
				endBusy = box.live(t, "a-burn") // so the first turn stays here
			}
			e2ePrime(t, pool)
			if got := laptop.turn(t, "s1"); got.ServedBy != "fourteen" {
				t.Fatalf("turn 1 served by %q; want fourteen", got.ServedBy)
			}
			endBusy()
			e2eRefetch(t, pool)
			if c.asks > 0 {
				box.calibrate(t, map[string]string{"a-burn": selectacct.VerdictEligible})
				box.fillsAfterOffers(t, "a-burn")
			}
			laptop.upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
				if account == "fourteen" {
					e2eRejected(w)
					return true
				}
				return false
			})
			if got := laptop.turn(t, "s1"); got.Status != http.StatusOK || got.ServedBy != "fifteen" {
				t.Fatalf("turn 2: status %d served by %q; want fifteen", got.Status, got.ServedBy)
			}
			if turns := box.seen(); len(turns) != c.asks || c.asks > 0 && (turns[0].Target != "a-burn" || turns[0].Refused != selectacct.VerdictAtCap) {
				t.Errorf("box turns %+v; want %d, refused for a-burn", turns, c.asks)
			}
			if account, held := e2eHold(pool, "s1"); held {
				t.Errorf("the chat is held on the box's %q; it was served here", account)
			}
			laptop.upstream.setAnswer(nil)
			if third := laptop.turn(t, "s1"); third.ServedBy != "fifteen" || len(box.seen()) != c.asks {
				t.Errorf("turn 3 served by %q, and the box was asked %d times", third.ServedBy, len(box.seen()))
			}
		})
	}
}

// Trouble at the provider says nothing about an account (P8): the box asks again on the same
// one, its client hears of it if it lasts, and the chat stays where it is.
func TestCrossPoolUpstream503OnHeldTurnKeepsTheHold(t *testing.T) {
	for name, c := range map[string]struct{ refusals, status int }{"once": {1, http.StatusOK}, "for longer": {1000, http.StatusServiceUnavailable}} {
		t.Run(name, func(t *testing.T) {
			box := e2eIncidentBox(t)
			laptop := newE2ELaptop(t, e2eIncidentLocal(), box.newPool())
			e2ePrime(t, laptop.server.firstPeer())
			if got := laptop.turn(t, "s1"); got.ServedBy != "chip-5" {
				t.Fatalf("turn 1 served by %q; want chip-5", got.ServedBy)
			}
			var asked atomic.Int64
			box.upstream.setAnswer(func(_ string, w http.ResponseWriter) bool {
				if asked.Add(1) > int64(c.refusals) {
					return false
				}
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`)
				return true
			})
			if got := laptop.turn(t, "s1"); got.Status != c.status || asked.Load() < 2 {
				t.Errorf("turn 2: status %d after %d tries, want %d after more than one", got.Status, asked.Load(), c.status)
			}
			for _, hit := range box.upstream.accounts() {
				if hit != "chip-5" {
					t.Errorf("the box asked %v; want chip-5 alone", box.upstream.accounts())
				}
			}
			if hits := laptop.upstream.accounts(); len(hits) != 0 {
				t.Errorf("the turn was served here too: %v", hits)
			}
			box.upstream.setAnswer(nil)
			if third := laptop.turn(t, "s1"); third.ServedBy != "chip-5" {
				t.Errorf("turn 3 served by %q; want chip-5", third.ServedBy)
			}
		})
	}
}

// A forced switch that a refusal hands back to local failover leaves the
// give-up stage armed: when the local failover account is spent too, the turn
// is still offered to the box's best remaining eligible account (targeted),
// rather than the client getting the last local 429. The forced switch used to
// spend the give-up stage's once-per-turn guard.
func TestCrossPoolForcedSwitchBackToLocalLeavesTheGiveUpStageArmed(t *testing.T) {
	now := time.Now()
	box := newE2EBox(t, map[string]string{
		"a-burn": e2eUsage(now, 10, 150*time.Minute, 96, 16*time.Hour),
		"b7d":    e2eUsage(now, 0, 4*time.Hour, 0, 167*time.Hour),
	})
	laptop := newE2ELaptop(t, map[string]string{
		"fourteen": e2eUsage(now, 0, 4*time.Hour, 0, 120*time.Hour),
		"fifteen":  e2eUsage(now, 0, 4*time.Hour, 50, 150*time.Hour),
	}, box.newPool())
	pool := laptop.server.firstPeer()

	endBusy := box.live(t, "a-burn")
	e2ePrime(t, pool)
	if got := laptop.turn(t, "s1"); got.ServedBy != "fourteen" {
		t.Fatalf("turn 1 served by %q; want fourteen", got.ServedBy)
	}
	endBusy()
	e2eRefetch(t, pool)
	box.calibrate(t, map[string]string{"a-burn": selectacct.VerdictEligible, "b7d": selectacct.VerdictEligible})
	box.fillsAfterOffers(t, "a-burn")

	// Both local accounts are spent: fourteen forces the switch, a-burn wins
	// and refuses, fifteen (x2) outranks b7d and is tried, and is spent too.
	laptop.upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
		e2eRejected(w)
		return true
	})
	got := laptop.turn(t, "s1")
	turns := box.seen()
	if got.Status != http.StatusOK || got.ServedBy != "b7d" {
		t.Fatalf("turn 2: status %d served by %q, box turns %+v; local ran out, so the box's b7d serves", got.Status, got.ServedBy, turns)
	}
	if len(turns) != 2 || turns[0].Target != "a-burn" || turns[1].Target != "b7d" {
		t.Fatalf("box turns %+v; want a-burn refused, then b7d targeted", turns)
	}
	if hits := laptop.upstream.accounts(); len(hits) < 3 || hits[len(hits)-1] != "fifteen" {
		t.Fatalf("laptop upstream hits %v; fifteen is tried before the box's lower b7d", hits)
	}
}

// A 5xx that carries anthropic-ratelimit-unified-status: rejected is the
// target's window being spent, not provider overload
// (targetedOverloadRetryTransport, stampTargetedResponse). The box does not
// retry it and refuses it (forced), so the laptop ends the hold on chip-5 and
// recomputes: nothing else on the incident box is eligible, so a local account
// serves this very turn. Kills the fix-up-1 mutants N7 (stamped overload: the
// client got the 529, the session stayed held on the spent chip-5) and N6
// (retried the spent window three times with backoff).
func TestCrossPoolRejected5xxOnATargetIsASpentWindowNotOverload(t *testing.T) {
	box := e2eIncidentBox(t)
	laptop := newE2ELaptop(t, e2eIncidentLocal(), box.newPool())
	e2ePrime(t, laptop.server.firstPeer())
	if got := laptop.turn(t, "s1"); got.ServedBy != "chip-5" {
		t.Fatalf("turn 1 served by %q; want chip-5", got.ServedBy)
	}
	box.upstream.setAnswer(func(account string, w http.ResponseWriter) bool {
		if account != "chip-5" {
			return false
		}
		w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
		w.Header().Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10))
		w.WriteHeader(529)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`)
		return true
	})
	got := laptop.turn(t, "s1")
	if got.Status != http.StatusOK || !e2eLocalAccount(got.ServedBy) {
		t.Fatalf("turn 2: status %d served by %q, box turns %+v; a rejected 5xx is a spent window: refuse, recompute, serve locally", got.Status, got.ServedBy, box.seen())
	}
	if account, held := e2eHold(laptop.server.firstPeer(), "s1"); held {
		t.Fatalf("s1 still held on the box's %q after its window was spent", account)
	}
	if hits := box.upstream.accounts(); len(hits) != 2 {
		t.Fatalf("box upstream hits %v; want 2 (turn 1, the rejected 5xx): a spent window is not retried as overload", hits)
	}
}
