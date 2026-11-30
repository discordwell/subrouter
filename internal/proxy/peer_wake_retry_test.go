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

// PATCHES §123: a turn held for a peer retries as soon as the peer answers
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
	default:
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
		policy.peerAnswered()
		time.Sleep(100 * time.Millisecond)
	}
	if got := rig.dials.Load(); got != dials {
		t.Fatalf("a peer answering made a hold for the local upstream retry (%d dials -> %d)", dials, got)
	}
	cancel()
	<-done
	rig.settle(t, 1)
}
