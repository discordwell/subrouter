package proxy

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// PATCHES §126: a turn held for a peer retries as soon as the peer answers
// again, and every other hold keeps its backoff.

// slowHoldPolicy retries no sooner than 5 s after an attempt, so a turn
// answered sooner than that was woken.
func slowHoldPolicy() *HoldPolicy {
	return &HoldPolicy{Deadline: 40 * time.Second, MaxRequests: 8, MaxBytes: 1 << 20,
		baseBackoff: 10 * time.Second, maxBackoff: 30 * time.Second}
}

// A health check that one of two peers answers, on a turn that came in after,
// wakes the turn held before it for either.
func TestAHealthCheckThePeerAnswersWakesTheTurnsHeldForIt(t *testing.T) {
	gone, w := newWakeBox(t, refusing), newWakeBox(t, refusing)
	gone.pool.WithName("gone")
	policy := slowHoldPolicy()
	rig := newHoldRig(t, holdRigOptions{hold: policy, upstream: noLocalUpstream(t), exhausted: true, peers: []*RemotePool{gone.pool, w.pool}})
	held := make(chan heldTurn, 1)
	go func() { held <- wakeTurn(rig, "held-session") }()
	waitFor(t, "the first turn to be held", func() bool { return policy.Active() == 1 })
	// The box comes back; the next turn's check finds it.
	w.start(t)
	if got := wakeTurn(rig, "new-session"); got.status != http.StatusOK {
		t.Fatalf("the new turn got %d %q", got.status, got.body)
	}
	answered := time.Now()
	select {
	case got := <-held:
		gap := time.Since(answered)
		t.Logf("the held turn was served %s after the new turn's health check", gap.Round(time.Millisecond))
		if got.status != http.StatusOK || gap > time.Second {
			t.Fatalf("the held turn got %d after %s; want 200 at once", got.status, gap)
		}
	case <-time.After(time.Second):
		t.Fatalf("the held turn was not served within 1 s of the peer answering its health check; logs:\n%s", rig.logs.String())
	}
	rig.settle(t, 2)
}

// A hold that waits for no peer -- this daemon's own upstream cannot be
// dialed -- keeps its backoff when a peer answers.
func TestAHoldForTheLocalUpstreamKeepsItsBackoffWhenAPeerAnswers(t *testing.T) {
	policy := slowHoldPolicy()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rig := newHoldRig(t, holdRigOptions{hold: policy, upstream: noLocalUpstream(t),
		accounts:  []accounts.Account{{ID: "one@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-one"}},
		failDials: func(int64) error { return refusedFailure() }})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = rig.turn(t, ctx, nil)
	}()
	waitFor(t, "the turn to be held", func() bool { return policy.Active() == 1 })
	dials := rig.dials.Load()
	for range 5 {
		policy.peerAnswered("box")
		time.Sleep(100 * time.Millisecond)
	}
	if got := rig.dials.Load(); got != dials {
		t.Fatalf("a peer answering made a hold for the local upstream retry (%d dials -> %d)", dials, got)
	}
	cancel()
	<-done
	rig.settle(t, 1)
}

// PATCHES §133: a held turn retries early only when a peer it waits for
// answers again.

func pinnedTurn(t *testing.T, rig *holdRig, account string) heldTurn {
	resp, body, err := rig.turn(t, context.Background(), pinned(account))
	if err != nil {
		return heldTurn{status: -1, body: err.Error()}
	}
	return heldTurn{resp.StatusCode, body}
}

// A turn held for router does not retry when mirror answers a check.
func TestAPeerThatAnswersRetriesOnlyTheTurnsHeldForIt(t *testing.T) {
	policy := slowHoldPolicy()
	peerA, peerB := newPinPeer(t, "acct-a"), newPinPeer(t, "acct-b")
	router := newWakeBoxServing(t, refusing, peerA.recording(peerA.proxy(t)))
	mirror := newWakeBoxServing(t, refusing, peerB.recording(peerB.proxy(t)))
	router.pool.Token, mirror.pool.Token = holdTestProxyToken, holdTestProxyToken
	router.pool.WithName("router")
	mirror.pool.WithName("mirror")
	router.pool.admin.store(remotePoolUsagePath, []byte(`[{"id":"acct-a","provider":"claude"}]`), nil)
	mirror.pool.admin.store(remotePoolUsagePath, []byte(`[{"id":"acct-b","provider":"claude"}]`), nil)
	rig := newHoldRig(t, holdRigOptions{hold: policy, upstream: noLocalUpstream(t), exhausted: true,
		peers: []*RemotePool{router.pool, mirror.pool}})
	go pinnedTurn(t, rig, "acct-a")
	waitFor(t, "the turn for router to be held", func() bool { return policy.Active() == 1 })
	before := router.refused.Load()

	mirror.start(t)
	if got := pinnedTurn(t, rig, "acct-b"); got.status != http.StatusOK || !strings.Contains(got.body, "msg_acct-b") {
		t.Fatalf("the turn for mirror got %d %q; logs:\n%s", got.status, got.body, rig.logs.String())
	}
	time.Sleep(time.Second)
	if now := router.refused.Load(); now != before {
		t.Fatalf("router was dialed %d times after mirror answered, before the backoff: the turn held for router retried", now-before)
	}
	router.start(t)
	rig.settle(t, 2)
}
