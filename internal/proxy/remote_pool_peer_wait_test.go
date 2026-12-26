package proxy

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
)

// PATCHES §67 on a session held on a box whose turn cannot reach it. A turn
// the box may be running is never sent to it again (PATCHES §58), and a side
// request never waits for the box. Each test drives the whole handler
// through the hold rig, with the box a contractBox that publishes verdicts
// and honours targets.

// peerWaitRig is a laptop with one local account and box S, holding
// hold-session on S's s-acct with every dial to S going through fail, and
// opts' hold. local counts the turns the local upstream served.
func peerWaitRig(t *testing.T, opts holdRigOptions, fail func(n int64) error) (rig *holdRig, box *contractBox, dials, local *atomic.Int64) {
	t.Helper()
	box = newContractBox(t, eligibleBoxAccount("s-acct"))
	dials = cutPeer(t, box.pool, fail)
	local = new(atomic.Int64)
	opts.upstream = func(w http.ResponseWriter, r *http.Request) {
		local.Add(1)
		answerOK(w, r)
	}
	opts.peers = []*RemotePool{box.pool}
	rig = newHoldRig(t, opts)
	holdOn(t, box.pool, "hold-session", "s-acct")
	return rig, box, dials, local
}

func openBreaker(pool *RemotePool) {
	pool.breaker.mu.Lock()
	pool.breaker.openUntil = time.Now().Add(remotePoolCooldown)
	pool.breaker.failures = remotePoolFailuresToOpen - 1
	pool.breaker.mu.Unlock()
}

// The connection breaks after the box had the whole turn. It may be running it,
// so only the client may send it again, and the client hears of it at once,
// whether or not this daemon could serve the turn. What it sends then is a new
// request, which the box takes.
func TestATurnWhoseConnectionBreaksGoesBackToTheClientAtOnce(t *testing.T) {
	for _, spent := range []bool{false, true} {
		t.Run("local spent "+strconv.FormatBool(spent), func(t *testing.T) {
			var peerSeen atomic.Int64
			rig := newHoldRig(t, holdRigOptions{
				hold:      waitsFor(20 * time.Second),
				upstream:  noLocalUpstream(t),
				exhausted: spent,
				peer: func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if peerSeen.Add(1) == 1 {
						panic(http.ErrAbortHandler)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"id":"msg_box","type":"message"}`))
				},
			})
			cutPeer(t, rig.pool, func(int64) error { return nil })
			holdOn(t, rig.pool, "hold-session", "peer-acct")
			started := time.Now()
			resp, body, err := rig.turn(t, context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if took := time.Since(started); resp.StatusCode != http.StatusBadGateway || took > 10*time.Second || peerSeen.Load() != 1 || rig.countLog("proxy hold started") != 0 {
				t.Fatalf("status = %d body = %q after %v, the box saw it %d times, want a 502 at once and one turn there; logs:\n%s",
					resp.StatusCode, body, took, peerSeen.Load(), rig.logs.String())
			}
			if account, held := holdAccount(rig.pool, "hold-session"); !held || account != "peer-acct" {
				t.Fatalf("hold = %q/%v, want peer-acct kept", account, held)
			}
			resp, body, err = rig.turn(t, context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			rig.settle(t, 2)
			if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_box") || peerSeen.Load() != 2 {
				t.Fatalf("sent again: status = %d body = %q, the box saw %d turns, want its answer; logs:\n%s", resp.StatusCode, body, peerSeen.Load(), rig.logs.String())
			}
		})
	}
}

// A side request (count_tokens) of a session held on a box, warm there, is
// served locally at once when it cannot reach the box, because the box's
// breaker is open or the dial fails. It never waits for the box (design C11).
func TestASideRequestOfAHeldSessionNeverWaitsForItsBox(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fail    func(t *testing.T) func(int64) error
		breaker bool
	}{
		{name: "the breaker is open", fail: func(*testing.T) func(int64) error { return func(int64) error { return nil } }, breaker: true},
		{name: "the dial fails", fail: func(t *testing.T) func(int64) error { return func(int64) error { return realDialTimeout(t) } }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig, box, _, local := peerWaitRig(t, holdRigOptions{hold: waitsFor(relay.DefaultWait)}, tc.fail(t))
			if tc.breaker {
				openBreaker(box.pool)
			}
			resp, body, err := rig.post(t, context.Background(), "/v1/messages/count_tokens", nil)
			if err != nil {
				t.Fatal(err)
			}
			rig.settle(t, 1)
			logs := rig.logs.String()
			if strings.Contains(logs, "warm_wait") || rig.countLog("proxy hold started") != 0 {
				t.Fatalf("a side request waited for its box; logs:\n%s", logs)
			}
			if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_held") || local.Load() != 1 {
				t.Fatalf("status = %d body = %q local %d, want the local upstream's 200; logs:\n%s", resp.StatusCode, body, local.Load(), logs)
			}
			if account, held := holdAccount(box.pool, "hold-session"); !held || account != "s-acct" {
				t.Fatalf("hold on S = %q/%v, want s-acct kept", account, held)
			}
		})
	}
}

// The connection breaks while the turn is still on its way out. No box can run a
// part of one, so the turn waits and goes to its box again, and the client hears
// nothing of it.
func TestATurnThatDidNotGoOutWholeIsSentAgain(t *testing.T) {
	var peerSeen atomic.Int64
	rig := newHoldRig(t, holdRigOptions{hold: waitsFor(20 * time.Second), upstream: noLocalUpstream(t), peer: func(w http.ResponseWriter, r *http.Request) {
		if peerSeen.Add(1) == 1 {
			panic(http.ErrAbortHandler) // with most of it unread
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_box","type":"message"}`))
	}})
	cutPeer(t, rig.pool, func(int64) error { return nil })
	holdOn(t, rig.pool, "hold-session", "peer-acct")
	long := `{"model":"claude-opus-5-5","max_tokens":16,"messages":[{"role":"user","content":"` + strings.Repeat("hi ", 8<<20) + `"}]}` // more than two sockets hold
	resp, body, err := rig.send(t, promptly(t), "/v1/messages", long, nil)
	rig.settle(t, 1)
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_box") || peerSeen.Load() != 2 {
		t.Fatalf("%v %q %v, the box saw %d turns, want its answer to the second; logs:\n%s", resp, body, err, peerSeen.Load(), rig.logs.String())
	}
}
