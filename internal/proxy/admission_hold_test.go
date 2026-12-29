package proxy

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
)

// PATCHES §67, 5a: a turn the admission gate turns away because its account's
// queue is full is held (PATCHES §58) and runs again until a slot frees,
// instead of reaching the client as a 503.

// newDrainedHoldRig is newHoldRig for a test that runs more handlers than
// the rig's per-run channel holds: it empties that channel until the daemon
// has closed. The stop is registered first, so it runs after the rig's own
// cleanups, by which time no handler is left to send.
func newDrainedHoldRig(t *testing.T, opts holdRigOptions) *holdRig {
	t.Helper()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	rig := newHoldRig(t, opts)
	go func() {
		for {
			select {
			case <-rig.handled:
			case <-stop:
				return
			}
		}
	}()
	return rig
}

// fewTurns is how many run at once at the gate of these tests.
const fewTurns = 6

// fillGate has send ask for as many turns of one session as the gate's only
// account runs and queues. The first is placed before the rest come: a turn
// placed once 16 wait finds the account closed to new sessions, and gets a 503.
func fillGate(t *testing.T, gate *admissionControl, send func()) {
	t.Helper()
	for sent := range fewTurns + defaultAdmissionQueue {
		send()
		if sent == 0 {
			waitFor(t, "the first turn in flight", func() bool { return gateHolds(gate, 1, 0) })
		}
	}
	waitFor(t, "six turns in flight and 64 queued", func() bool {
		return gateHolds(gate, fewTurns, defaultAdmissionQueue)
	})
}

func gateHolds(gate *admissionControl, active, queued int) bool {
	accounts := gate.snapshot().Accounts
	return len(accounts) == 1 && accounts[0].Active == active && accounts[0].Queued == queued
}

// The only account has six turns in flight and 64 queued. The 71st turn gets no answer while the queue is full, and is
// served once the six finish and the queue drains. Every turn is a 200.
// Nothing else in this package hears it when a turn that never waited gives back a place among those that wait.
func TestTheTurnAFullAdmissionQueueTurnsAwayIsHeldUntilASlotFrees(t *testing.T) {
	gate := testAdmissionControl(fewTurns, defaultAdmissionQueue)
	release := make(chan struct{})
	var served atomic.Int64
	policy := waitsFor(time.Minute)
	policy.MaxRequests = relay.DefaultRoom
	rig := newDrainedHoldRig(t, holdRigOptions{hold: policy, admission: gate, upstream: func(w http.ResponseWriter, r *http.Request) {
		<-release
		served.Add(1)
		answerOK(w, r)
	}})
	var freeOnce sync.Once
	free := func() { freeOnce.Do(func() { close(release) }) }
	t.Cleanup(free)
	statuses := make(chan int, fewTurns+defaultAdmissionQueue+1)
	send := func() {
		resp, _, err := rig.turn(t, context.Background(), nil)
		if err != nil {
			statuses <- 0
			return
		}
		statuses <- resp.StatusCode
	}
	fillGate(t, gate, func() { go send() })

	go send()
	deadline := time.Now().Add(10 * time.Second)
	for rig.countLog("proxy hold started") != 1 {
		select {
		case status := <-statuses:
			t.Fatalf("a turn was answered %d while the queue was full; want the 71st held; logs:\n%s", status, rig.logs.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the 71st turn was never held; logs:\n%s", rig.logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := served.Load(); n != 0 {
		t.Fatalf("calibration: %d turns served before the slots freed", n)
	}
	if chats := gate.snapshot().Sessions; len(chats) != 1 || chats[0].Active != fewTurns || chats[0].Queued != defaultAdmissionQueue || chats[0].Peak != fewTurns+defaultAdmissionQueue {
		t.Errorf("the traffic page shows %+v, want one chat with all of the turns", chats)
	}

	free()
	for range fewTurns + defaultAdmissionQueue + 1 {
		if status := <-statuses; status != http.StatusOK {
			t.Fatalf("a turn was answered %d, want every turn served; logs:\n%s", status, rig.logs.String())
		}
	}
	if n := served.Load(); n != fewTurns+defaultAdmissionQueue+1 {
		t.Fatalf("the upstream served %d turns, want %d", n, fewTurns+defaultAdmissionQueue+1)
	}
	logs := rig.logs.String()
	if rig.countLog("proxy hold started") != 1 || !strings.Contains(logs, "reason="+admissionReasonQueueFull) {
		t.Fatalf("want one hold start naming the full queue; logs:\n%s", logs)
	}
	if rig.countLog("proxy hold ended") != 1 || !strings.Contains(logs, "outcome=answered") {
		t.Fatalf("want one hold end, answered; logs:\n%s", logs)
	}
}

// A targeted turn (X-Subrouter-Target-Account, the account a peer's ranking
// chose) that a full queue turns away gets the targeted 429 at once, unheld,
// so its sender recomputes (PATCHES §67.6). This one arrives with no hop,
// the only way a targeted turn reaches the hold at all.
func TestATargetedTurnAFullAdmissionQueueTurnsAwayIsNotHeld(t *testing.T) {
	gate := testAdmissionControl(fewTurns, defaultAdmissionQueue)
	release := make(chan struct{})
	policy := waitsFor(3 * time.Second)
	policy.MaxRequests = relay.DefaultRoom
	rig := newDrainedHoldRig(t, holdRigOptions{hold: policy, admission: gate, upstream: func(w http.ResponseWriter, r *http.Request) {
		<-release
		answerOK(w, r)
	}})
	var freeOnce sync.Once
	free := func() { freeOnce.Do(func() { close(release) }) }
	t.Cleanup(free)
	done := make(chan struct{}, fewTurns+defaultAdmissionQueue)
	fillGate(t, gate, func() {
		go func() {
			_, _, _ = rig.turn(t, context.Background(), nil)
			done <- struct{}{}
		}()
	})
	resp, body, err := rig.turn(t, context.Background(), http.Header{remotePoolTargetAccountHeader: {"one@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	logs := rig.logs.String()
	free()
	for range fewTurns + defaultAdmissionQueue {
		<-done
	}
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get(subrouterReasonHeader) != admissionReasonQueueFull {
		t.Fatalf("status %d reason %q body %q; want the targeted queue-full 429; logs:\n%s", resp.StatusCode, resp.Header.Get(subrouterReasonHeader), body, logs)
	}
	if n := strings.Count(logs, "proxy hold started"); n != 0 {
		t.Fatalf("%d holds started; a targeted turn a full queue turns away must get its 429 at once; logs:\n%s", n, logs)
	}
}
