package proxy

import (
	"context"
	"net/http"
	"os"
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

// flagAppears returns when the wake box's flag file appears: the wake
// command's last act before it exits.
func flagAppears(t *testing.T, w *wakeBox) <-chan time.Time {
	t.Helper()
	seen := make(chan time.Time, 1)
	go func() {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if w.up() {
				seen <- time.Now()
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	return seen
}

func TestAHeldTurnIsServedAsSoonAsTheWakeCommandExits(t *testing.T) {
	w := newWakeBox(t, refusing)
	w.arm(t, w.script(t, "sleep 1\ntouch "+w.flag))
	policy := slowHoldPolicy()
	rig := newHoldRig(t, holdRigOptions{hold: policy, upstream: noLocalUpstream(t), exhausted: true, peers: []*RemotePool{w.pool}})
	flag := flagAppears(t, w)
	got := wakeTurn(rig, "wake-session")
	answered := time.Now()
	rig.settle(t, 1)
	if got.status != http.StatusOK || !strings.Contains(got.body, "msg_box") {
		t.Fatalf("got %d %q; logs:\n%s", got.status, got.body, rig.logs.String())
	}
	var exited time.Time
	select {
	case exited = <-flag:
	case <-time.After(5 * time.Second): // the watcher may see the flag after the answer
		t.Fatal("the turn was served before the wake command ran")
	}
	gap := answered.Sub(exited)
	t.Logf("served %s after the wake command's last act", gap.Round(time.Millisecond))
	if gap > time.Second {
		t.Fatalf("the held turn was served %s after the wake command exited; want it at once, not at the next 5-10 s backoff; logs:\n%s",
			gap, rig.logs.String())
	}
	if rig.countLog("proxy hold started") != 1 || w.runs() != 1 {
		t.Fatalf("holds %d, wake runs %d; want one each", rig.countLog("proxy hold started"), w.runs())
	}
}

// A wake command that fails says nothing, but a health check the peer then
// answers, on a turn that came in after, wakes the turn held before it.
func TestAHealthCheckThePeerAnswersWakesTheTurnsHeldForIt(t *testing.T) {
	w := newWakeBox(t, refusing)
	w.arm(t, w.script(t, "exit 1"))
	policy := slowHoldPolicy()
	rig := newHoldRig(t, holdRigOptions{hold: policy, upstream: noLocalUpstream(t), exhausted: true, peers: []*RemotePool{w.pool}})
	held := make(chan heldTurn, 1)
	go func() { held <- wakeTurn(rig, "held-session") }()
	waitFor(t, "the first turn to be held", func() bool { return policy.Active() == 1 })
	waitFor(t, "the failed run to end", func() bool { return rig.countLog("peer wake ended") == 1 })
	// The box comes back on its own; the next turn's check finds it.
	if err := os.WriteFile(w.flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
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

// stoppedPair is two stopped boxes behind silent edges, each with a wake
// command: router, which last listed acct-a and whose command fails, and
// mirror, which last listed acct-b and whose command starts it after a second.
func stoppedPair(t *testing.T, policy *HoldPolicy) (*holdRig, *wakeBox, *wakeBox) {
	t.Helper()
	peerA, peerB := newPinPeer(t, "acct-a"), newPinPeer(t, "acct-b")
	router := newWakeBoxServing(t, blackholing, peerA.recording(peerA.proxy(t)))
	mirror := newWakeBoxServing(t, blackholing, peerB.recording(peerB.proxy(t)))
	router.pool.Token, mirror.pool.Token = holdTestProxyToken, holdTestProxyToken
	router.arm(t, router.script(t, "exit 1"))
	mirror.arm(t, mirror.script(t, "sleep 1\ntouch "+mirror.flag))
	router.pool.WithName("router")
	mirror.pool.WithName("mirror")
	router.pool.admin.store(remotePoolUsagePath, []byte(`[{"id":"acct-a","provider":"claude"}]`), nil)
	mirror.pool.admin.store(remotePoolUsagePath, []byte(`[{"id":"acct-b","provider":"claude"}]`), nil)
	rig := newHoldRig(t, holdRigOptions{hold: policy, upstream: noLocalUpstream(t), exhausted: true,
		peers: []*RemotePool{router.pool, mirror.pool}})
	return rig, router, mirror
}

func pinnedTurn(t *testing.T, rig *holdRig, account string) heldTurn {
	resp, body, err := rig.turn(t, context.Background(), pinned(account))
	if err != nil {
		return heldTurn{status: -1, body: err.Error()}
	}
	return heldTurn{resp.StatusCode, body}
}

// A turn held for router does not retry when mirror's wake ends; the turn
// held for mirror does, and is served at once.
func TestAWakeThatEndsRetriesOnlyTheTurnsHeldForItsPeer(t *testing.T) {
	policy := slowHoldPolicy()
	rig, router, mirror := stoppedPair(t, policy)
	forRouter := make(chan heldTurn, 1)
	go func() { forRouter <- pinnedTurn(t, rig, "acct-a") }()
	waitFor(t, "the turn for router to be held", func() bool { return policy.Active() == 1 })
	waitFor(t, "router's failed run to end", func() bool { return rig.countLog(`msg="peer wake ended" remote=router`) == 1 })
	checks, _ := edgeLines(router)

	flag := flagAppears(t, mirror)
	got := pinnedTurn(t, rig, "acct-b")
	answered := time.Now()
	if got.status != http.StatusOK || !strings.Contains(got.body, "msg_acct-b") {
		t.Fatalf("the turn for mirror got %d %q; logs:\n%s", got.status, got.body, rig.logs.String())
	}
	if gap := answered.Sub(<-flag); gap > time.Second {
		t.Fatalf("the turn for mirror was served %s after its wake ended; want at once", gap)
	}
	time.Sleep(1500 * time.Millisecond)
	if now, _ := edgeLines(router); now != checks {
		t.Fatalf("router's edge took %d checks after mirror's wake ended, before the backoff: the turn held for router retried when mirror answered; logs:\n%s",
			now-checks, rig.logs.String())
	}
	if policy.Active() != 1 {
		t.Fatalf("%d holds active, want the one for router", policy.Active())
	}
	select {
	case got := <-forRouter:
		t.Fatalf("the turn held for router ended with %d %q", got.status, got.body)
	default:
	}
	rig.settle(t, 1)
}

// A turn that could reach neither box waits for both: mirror's wake ending
// retries it at once, and mirror serves it.
func TestATurnHeldForEveryUnreachablePeerRetriesWhenAnyOfThemAnswers(t *testing.T) {
	policy := slowHoldPolicy()
	rig, _, mirror := stoppedPair(t, policy)
	flag := flagAppears(t, mirror)
	got := wakeTurn(rig, "both-stopped")
	answered := time.Now()
	rig.settle(t, 1)
	if got.status != http.StatusOK || !strings.Contains(got.body, "msg_acct-b") {
		t.Fatalf("got %d %q; logs:\n%s", got.status, got.body, rig.logs.String())
	}
	var woken time.Time
	select {
	case woken = <-flag:
	default:
		t.Fatal("the turn was served before mirror's wake ran")
	}
	if gap := answered.Sub(woken); gap > 2*time.Second {
		t.Fatalf("the turn was served %s after mirror's wake ended; want it soon after, not at the 5-10 s backoff; logs:\n%s", gap, rig.logs.String())
	}
	if !strings.Contains(rig.logs.String(), "proxy hold started") {
		t.Fatalf("the turn was never held; logs:\n%s", rig.logs.String())
	}
}
