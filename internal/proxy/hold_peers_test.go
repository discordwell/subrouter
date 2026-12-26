package proxy

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// switchablePeer refuses every dial to pool while down is set. With readFirst
// it reads the peer's usage before the outage, so the ranking has verdicts;
// without, it has none, as after a daemon restart during an outage.
func switchablePeer(t *testing.T, pool *RemotePool, down *atomic.Bool, readFirst bool) {
	t.Helper()
	if readFirst {
		if snapshot := pool.usageForDecision(time.Now().Add(5 * time.Second)); !snapshot.Reachable {
			t.Fatalf("the peer's usage read failed before the outage: %s", snapshot.Err)
		}
	}
	transport := pool.client.Transport.(*http.Transport)
	transport.CloseIdleConnections()
	transport.DisableKeepAlives = true
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if down.Load() {
			return nil, refusedFailure()
		}
		return dial(ctx, network, addr)
	}
}

type heldTurn struct {
	status int
	body   string
}

// bringBack ends the outage: the peers answer again and their breakers'
// cooldowns have run out, as they do within 30 s of the network returning.
func bringBack(down *atomic.Bool, pools []*RemotePool) {
	down.Store(false)
	for _, p := range pools {
		p.breaker.mu.Lock()
		p.breaker.openUntil = time.Now().Add(-time.Millisecond)
		p.breaker.mu.Unlock()
	}
}

// The last resort moves on to the next peer when the first cannot be dialed:
// nothing was sent, so the second peer serves the turn at once, unheld.
func TestLastResortMovesOnWhenAPeerCannotBeDialed(t *testing.T) {
	boxA := newContractBox(t, eligibleBoxAccount("acct-a"))
	boxB := newContractBox(t, eligibleBoxAccount("acct-b"))
	var downA, downB atomic.Bool
	downA.Store(true)
	switchablePeer(t, boxA.pool, &downA, false)
	switchablePeer(t, boxB.pool, &downB, false)
	rig := newHoldRig(t, holdRigOptions{hold: waitsFor(20 * time.Second), upstream: noLocalUpstream(t), exhausted: true,
		peers: []*RemotePool{boxA.pool, boxB.pool}})
	resp, body, err := rig.turn(t, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_box") {
		t.Fatalf("status = %d body = %q, want peer B's 200; logs:\n%s", resp.StatusCode, body, rig.logs.String())
	}
	if len(boxA.seen()) != 0 || len(boxB.seen()) != 1 {
		t.Fatalf("A saw %d turns and B %d, want 0 and 1", len(boxA.seen()), len(boxB.seen()))
	}
	if rig.countLog("proxy hold started") != 0 {
		t.Fatalf("held a turn a reachable peer could serve; logs:\n%s", rig.logs.String())
	}
}
