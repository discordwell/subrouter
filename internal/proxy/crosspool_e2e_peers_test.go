package proxy

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// e2eTwoPeers configures the laptop with both boxes, named, in that order, and
// reads both usage bodies.
func e2eTwoPeers(t *testing.T, laptop *e2eLaptop, a, b *e2eBox, prime bool) (*RemotePool, *RemotePool) {
	t.Helper()
	aPool, bPool := named("box-a", a.newPool()), named("box-b", b.newPool())
	laptop.server.PeerSet = boxes(aPool, bPool)
	if prime {
		e2ePrime(t, aPool)
		e2ePrime(t, bPool)
	}
	return aPool, bPool
}

// A chat that begins, or that has to leave its account, goes to the best account of all machines (the owner's P6 to P8,
// PATCHES §31), and stays there. Often it is told no on the way: an account has just got another chat, or its box is gone.
// Then what comes next of all of them has it, also of the same box, and a no does not use up the last look at the boxes
// when this machine has nobody left. A 529 that says that the limit is reached moves the chat too. Any other means trouble at
// the provider, which says nothing of the account: the chat stays, and its agent tries again. A 503 is trouble too, which this
// machine's front waits out.
func TestWhereAChatGoesAmongAllMachines(t *testing.T) {
	now := time.Now()
	fresh := func(rolls time.Duration) string { return e2eUsage(now, 0, 4*time.Hour, 0, rolls) }
	const day = 24 * time.Hour
	burns, half := e2eUsage(now, 10, 150*time.Minute, 96, 16*time.Hour), e2eUsage(now, 0, 4*time.Hour, 50, 150*time.Hour) // burns goes first and takes one chat
	own := map[string]string{"fourteen": fresh(5 * day), "fifteen": half}
	type pool = map[string]string
	for _, row := range []struct {
		name      string
		own, a, b pool
		busy      string // an account of a that has a chat of its own while this one begins
		fills     bool   // burns gets a chat of its own right after it was offered, from the turn on that asks for it
		gone      string // a, before anybody has read it or after
		spent     string // who has reached the limit by the second turn
		status    int    // how the provider says so
		trouble   bool   // it says no limit, and is well again after three tries
		begins    string // who answers the first turn
		goes      string // and the second and the third
		asks      int    // how often burns was asked in all
	}{
		{name: "the best refuses, and the other box is next", own: pool{"own": fresh(5 * day)}, a: pool{"burns": burns}, b: pool{"b": fresh(2 * day)}, fills: true, begins: "b", goes: "b", asks: 1},
		{name: "the best refuses, and this machine is next", own: pool{"own": fresh(5 * day)}, a: pool{"burns": burns}, b: pool{"b": fresh(6 * day)}, fills: true, begins: "own", goes: "own", asks: 1},
		{name: "a box is gone from the beginning", own: pool{"own": fresh(5 * day)}, a: pool{"burns": burns}, b: pool{"b": fresh(2 * day)}, gone: "before", begins: "b", goes: "b"},
		{name: "a box goes once it was read", own: pool{"own": fresh(5 * day)}, a: pool{"burns": burns}, b: pool{"b": fresh(2 * day)}, gone: "after", begins: "b", goes: "b"},
		{name: "its limit, and the second box is best", own: pool{"fourteen": fresh(2 * day), "fifteen": half}, a: pool{"a": fresh(4 * day)}, b: pool{"b": fresh(3 * day)}, spent: "fourteen", begins: "fourteen", goes: "b"},
		{name: "its limit, the best refuses, and this machine is next", own: own, a: pool{"burns": burns, "a": fresh(7 * day)}, busy: "burns", fills: true, spent: "fourteen", begins: "fourteen", goes: "fifteen", asks: 1},
		{name: "the same, and nobody here is left", own: own, a: pool{"burns": burns, "a": fresh(7 * day)}, busy: "burns", fills: true, spent: "fourteen fifteen", begins: "fourteen", goes: "a", asks: 1},
		{name: "its limit on a box, and this machine is next", own: own, a: pool{"burns": burns}, spent: "burns", status: 529, begins: "burns", goes: "fourteen", asks: 2},
		{name: "trouble at the provider of its box", own: own, a: pool{"burns": burns}, spent: "burns", status: 529, trouble: true, begins: "burns", goes: "burns", asks: 4},
		{name: "trouble there that is waited out", own: own, a: pool{"burns": burns}, spent: "burns", status: 503, trouble: true, begins: "burns", goes: "burns", asks: 4},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			a, laptop := newE2EBox(t, row.a), newE2ELaptop(t, row.own, nil)
			boxOfA, all := named("box-a", a.newPool()), []*e2eUpstream{a.upstream, laptop.upstream}
			laptop.server.PeerSet = boxes(boxOfA)
			ends := func() {}
			if row.gone == "before" {
				a.srv.Close()
			} else {
				if row.busy != "" {
					ends = a.live(t, row.busy)
				}
				e2ePrime(t, boxOfA)
			}
			if row.b != nil {
				b := newE2EBox(t, row.b)
				boxOfB := named("box-b", b.newPool())
				laptop.server.PeerSet, all = boxes(boxOfA, boxOfB), append(all, b.upstream)
				e2ePrime(t, boxOfB)
			}
			if row.gone == "after" {
				a.srv.Close()
			}
			fills := func() {
				if row.fills {
					a.fillsAfterOffers(t, "burns")
				}
			}
			if row.busy == "" {
				fills()
			}
			if row.status == http.StatusServiceUnavailable {
				waitsFor(time.Minute).on(&laptop.server)
			}
			handler := laptop.server.Handler()
			turn := func(want string) {
				t.Helper()
				began, got := time.Now(), e2eTurn(t, handler, "s", nil)
				if row.trouble && got.Status == 529 {
					got = e2eTurn(t, handler, "s", nil)
				}
				if got.Status != http.StatusOK || got.ServedBy != want || time.Since(began) > 5*time.Second {
					t.Fatalf("%d from %q after %s, want %s; the box saw %+v", got.Status, got.ServedBy, time.Since(began), want, a.seen())
				}
			}
			turn(row.begins)
			if ends(); row.busy != "" {
				e2eRefetch(t, boxOfA)
				fills()
			}
			var tries atomic.Int32
			for _, provider := range all {
				provider.setAnswer(func(account string, w http.ResponseWriter) bool {
					if row.trouble && tries.Add(1) > 3 {
						return false
					}
					if strings.Contains(row.spent, account) {
						if row.trouble {
							w.Header().Set("Retry-After", "1")
						} else {
							w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
							w.Header().Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10))
						}
						w.WriteHeader(max(row.status, http.StatusTooManyRequests))
						_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"x"}}`)
					}
					return strings.Contains(row.spent, account)
				})
			}
			turn(row.goes)
			turn(row.goes)
			asks := 0
			for _, target := range a.targets() {
				if target == "burns" {
					asks++
				}
			}
			if asks != row.asks {
				t.Errorf("the box was asked for its first account %d times, want %d: %+v", asks, row.asks, a.seen())
			}
		})
	}
}
