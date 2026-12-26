package proxy

import (
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/session"
)

// PATCHES §54, end to end on the e2eLaptop/e2eBox harness: the laptop restarts
// with box-held sessions on disk while its own network is still down. Nothing
// here names an API §54 added, so the file runs unchanged against the code
// before it, where the replay fails at its second step.

// e2eOfflineTransport fails every round trip as a dial timeout while offline is
// set: this machine with no network. It wraps both the laptop's peer client and
// its local upstream transport.
type e2eOfflineTransport struct {
	base    http.RoundTripper
	offline *atomic.Bool
}

// e2eColdLinkTransport fails the next model turn sent through it as a dial
// timeout, once, while cold is set: the first packet on an idle tailnet link,
// or a pooled keep-alive socket the box no longer has. The admin reads (GET)
// pass, so the one failure lands on the forward.
type e2eColdLinkTransport struct {
	base http.RoundTripper
	cold *atomic.Bool
}

// e2eRestartedLaptop is a laptop process that has just started: it knows these holds,
// it has no peer usage body yet, and every
// session it has not seen reads warm on its local pin (uptime under an hour).
func e2eRestartedLaptop(t *testing.T, box *e2eBox, local map[string]string, holds, pins map[string]string) (*e2eLaptop, *RemotePool) {
	t.Helper()
	pool := box.newPool()
	for sessionID, account := range holds {
		pool.delegations.set(session.ScopedSessionKey("claude", sessionID), time.Now(), PeerHoldIdleTTL, account, pool.name())
	}
	laptop := newE2ELaptop(t, local, pool)
	laptop.active.startedAt = time.Now()
	pool.admin.mu.Lock()
	delete(pool.admin.entries, remotePoolUsagePath)
	pool.admin.mu.Unlock()
	for sessionID, account := range pins {
		if _, err := laptop.store.Put("claude", sessionID, account, ""); err != nil {
			t.Fatal(err)
		}
	}
	return laptop, pool
}

// The 2026-10-09 22:44-22:48 replay. The laptop restarts at 22:44:20 with
// fdcd3806 and 46eeabf7 held on the box's acct-p and d6c27c01 on chip-a;
// its sessions.json pins are the local placeholders (46ee nine-alpha, fdcd
// main, d6c2 fifteen). Its network is down for the first minutes: every peer
// dial and every local upstream dial times out.
const (
	rebootFdcd = "fdcd3806"
	rebootSixE = "46eeabf7"
	rebootD6c2 = "d6c27c01"
)

// T16: a restart loses the box's usage body. When the first fetch misses the
// 250 ms decision budget (the box is slow) or fails, a held turn still goes to
// its hold's account; a box that then serves another account clears the hold.
func TestARestartedHeldTurnWithNoUsageBodyStillTargetsItsAccount(t *testing.T) {
	now := time.Now()
	local := map[string]string{"main": e2eUsage(now, 10, 3*time.Hour, 20, 120*time.Hour)}
	// ignore: the box places the turn itself.
	for _, ignore := range []bool{false, true} {
		t.Run("the box ignores the target "+strconv.FormatBool(ignore), func(t *testing.T) {
			box := newE2EBox(t, map[string]string{
				// acct-p is the busier of the two, so a box that places the
				// turn itself puts it on chip-a.
				"acct-p": e2eUsage(now, 40, 3*time.Hour, 60, 100*time.Hour),
				"chip-a": e2eUsage(now, 5, 3*time.Hour, 5, 100*time.Hour),
			})
			e2eMeasure(t, box.server)
			box.mu.Lock()
			// Blackholed: the laptop's admin read gives up after 3 s and no
			// body ever arrives, so the held turn here decides without one.
			box.usageDelay = time.Minute
			box.ignoreTarget = ignore
			box.mu.Unlock()
			laptop, pool := e2eRestartedLaptop(t, box, local, map[string]string{"s1": "acct-p"}, map[string]string{"s1": "main"})

			got := laptop.turn(t, "s1")
			if turns := box.seen(); len(turns) != 1 || turns[0].Target != "acct-p" || len(pool.cachedUsage().Body) != 0 {
				t.Fatalf("the box saw %+v, its usage body arrived=%v; want the held turn, targeted at acct-p, and no body", turns, len(pool.cachedUsage().Body) != 0)
			}
			account, held := e2eHold(pool, "s1")
			if ignore {
				if got.ServedBy != "chip-a" || held || len(e2eLogLines(laptop.logs, "remote pool peer substituted the target")) != 1 {
					t.Fatalf("served by %q, held=%v; want chip-a, no hold and one substitution line", got.ServedBy, held)
				}
				return
			}
			if got.ServedBy != "acct-p" || !held || account != "acct-p" {
				t.Fatalf("served by %q, hold %q/%v; want acct-p for both", got.ServedBy, account, held)
			}
		})
	}
}
