package proxy

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/relay"
	"github.com/discordwell/subrouter/session"
)

// A stranded chat waits. A warm session whose account cannot be reached
// waits for it at the front (PATCHES §67).

// promptly is a client that gives up after 10 s, so a turn held by mistake
// fails its test instead of hanging it.
func promptly(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// warmPeerRig is the laptop of 11/19: hold-session is held on box A's
// acct-a, box B has acct-b, which ranks above acct-a, and the local pool has
// its own account. local counts the turns the local upstream served.
type warmPeerRig struct {
	*holdRig
	boxA, boxB *contractBox
	dialsA     *atomic.Int64
	local      *atomic.Int64
}

func newWarmPeerRig(t *testing.T, policy *frontWait, localSpent bool, failA func(n int64) error) *warmPeerRig {
	t.Helper()
	return newWarmPeerRigGated(t, policy, localSpent, failA, nil)
}

func newWarmPeerRigGated(t *testing.T, policy *frontWait, localSpent bool, failA func(n int64) error, gate *admissionControl) *warmPeerRig {
	t.Helper()
	behind := eligibleBoxAccount("acct-a")
	behind.Score.Headroom, behind.Score.WeeklyHeadroom, behind.Score.WeeklyRemaining = 0.5, 0.5, 0.5
	boxA := newContractBox(t, behind)
	boxB := newContractBox(t, fourRefugeeBoxAccount("acct-b"))
	dialsA := cutPeer(t, boxA.pool, failA)
	cutPeer(t, boxB.pool, func(int64) error { return nil })
	local := new(atomic.Int64)
	rig := newHoldRig(t, holdRigOptions{
		hold: policy,
		upstream: func(w http.ResponseWriter, r *http.Request) {
			local.Add(1)
			answerOK(w, r)
		},
		exhausted: localSpent,
		peers:     []*RemotePool{asOlder(boxA.pool), asOlder(boxB.pool)},
		admission: gate,
	})
	holdOn(t, boxA.pool, "hold-session", "acct-a")
	return &warmPeerRig{holdRig: rig, boxA: boxA, boxB: boxB, dialsA: dialsA, local: local}
}

// turnDialsA is box A's dials less the health checks it answered: cutPeer
// keeps no connection, so each answered check had a dial of its own.
func (rig *warmPeerRig) turnDialsA() int64 {
	return rig.dialsA.Load() - rig.boxA.checks.Load()
}

func fourRefugeeBoxAccount(id string) boxAccount {
	account := eligibleBoxAccount(id)
	account.Score.Headroom, account.Score.WeeklyHeadroom, account.Score.WeeklyRemaining = 0.45, 0.45, 0.45
	account.Score.WeeklyResetAt = time.Now().Add(8 * time.Hour)
	return account
}

// answeredByAcctA checks the client got acct-a's answer from box A, and that
// neither the local pool nor box B was asked.
func (rig *warmPeerRig) answeredByAcctA(t *testing.T, resp *http.Response, body string) {
	t.Helper()
	logs := rig.logs.String()
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"served_by":"acct-a"`) {
		t.Fatalf("status = %d body = %q, want acct-a's answer once box A was back; logs:\n%s", resp.StatusCode, body, logs)
	}
	if turns := rig.boxA.seen(); len(turns) != 1 || turns[0].Target != "acct-a" {
		t.Fatalf("box A saw %+v, want the one turn, targeted at acct-a", turns)
	}
	if turns := rig.boxB.seen(); len(turns) != 0 {
		t.Fatalf("box B saw %+v, want nothing: the session's cache is on acct-a", turns)
	}
	if n := rig.local.Load(); n != 0 {
		t.Fatalf("the local upstream served %d turns, want none: the session's cache is on acct-a", n)
	}
	if account, held := holdAccount(rig.boxA.pool, "hold-session"); !held || account != "acct-a" {
		t.Fatalf("hold = %q, %v; want the session still held on acct-a", account, held)
	}
}

// A warm session's box cannot be dialed for a moment. The turn waits under
// the hold and gets acct-a's answer once a dial gets through, whether the
// local pool could have served it (the move to a local account) or is
// spent (the move to another box account).
func TestWarmPeerSessionWaitsForItsAccount(t *testing.T) {
	failures := []struct {
		cause string
		err   func(*testing.T) error
	}{
		{"dial_timeout", realDialTimeout},
		{"connection_refused", func(*testing.T) error { return refusedFailure() }},
		{"dns", func(*testing.T) error { return dnsFailure("box.example") }},
	}
	for _, local := range []struct {
		name  string
		spent bool
	}{{"local can serve", false}, {"local is spent", true}} {
		for _, failure := range failures {
			t.Run(local.name+"/"+failure.cause, func(t *testing.T) {
				rig := newWarmPeerRig(t, waitsFor(relay.DefaultWait), local.spent, peerDownFor(1, failure.err(t)))
				resp, body, err := rig.turn(t, promptly(t), nil)
				if err != nil {
					t.Fatal(err)
				}
				rig.settle(t, 1)
				rig.answeredByAcctA(t, resp, body)
				if dials := rig.turnDialsA(); dials != 2 {
					t.Fatalf("box A was dialed %d times besides the %d health checks it answered, want 2: the failed dial and the one that got through",
						dials, rig.boxA.checks.Load())
				}
				logs := rig.logs.String()
				if rig.countLog("proxy hold started") != 1 || !strings.Contains(logs, "reason=warm_wait:peer_unreachable") ||
					rig.countLog("outcome=answered") != 1 {
					t.Fatalf("want one hold naming the warm wait, answered; logs:\n%s", logs)
				}
			})
		}
	}
}

// After two strikes the breaker is open on an outage this machine cannot
// blame on the box, and the holds are kept. A warm session's turn is not
// dialed while the breaker is open; it waits, and goes to acct-a once the
// breaker lets it.
func TestWarmPeerSessionWaitsOutItsPeersOpenBreaker(t *testing.T) {
	for _, local := range []struct {
		name  string
		spent bool
	}{{"local can serve", false}, {"local is spent", true}} {
		t.Run(local.name, func(t *testing.T) {
			rig := newWarmPeerRig(t, waitsFor(relay.DefaultWait), local.spent, func(int64) error { return nil })
			rig.boxA.pool.breaker.mu.Lock()
			rig.boxA.pool.breaker.openUntil = time.Now().Add(300 * time.Millisecond)
			rig.boxA.pool.breaker.mu.Unlock()
			resp, body, err := rig.turn(t, promptly(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			rig.settle(t, 1)
			rig.answeredByAcctA(t, resp, body)
			// Only the attempt after the breaker let it may check.
			if dials, checks := rig.turnDialsA(), rig.boxA.checks.Load(); dials != 1 || checks > 1 {
				t.Fatalf("box A was dialed %d times besides the %d health checks it answered, want 1 and at most 1: nothing is dialed while its breaker is open",
					dials, checks)
			}
			logs := rig.logs.String()
			if rig.countLog("proxy hold started") != 1 || !strings.Contains(logs, "reason=warm_wait:peer_breaker_open") ||
				rig.countLog("outcome=answered") != 1 {
				t.Fatalf("want one hold naming the open breaker, answered; logs:\n%s", logs)
			}
		})
	}
}

// A session with nothing warm on the box moves at once, as today: a new
// session (no hold), one whose hold lapsed after the warm rule's hour,
// and one whose only hold is another request's pending claim (the box has
// served it nothing yet).
func TestColdPeerSessionMovesAtOnce(t *testing.T) {
	noHold := func(pool *RemotePool) {
		pool.delegations.clear(session.ScopedSessionKey("claude", "hold-session"))
	}
	lapsed := func(pool *RemotePool) {
		pool.delegations.set(session.ScopedSessionKey("claude", "hold-session"), time.Now().Add(-warmSessionIdleTTL-time.Minute),
			remotePoolDelegationTTLFor("claude"), "acct-a", pool.name())
	}
	claimed := func(pool *RemotePool) {
		key := session.ScopedSessionKey("claude", "hold-session")
		pool.delegations.clear(key)
		pool.delegations.claimTarget(key, time.Now(), remotePoolDelegationTTLFor("claude"), pool.name(), "acct-a")
	}
	cases := []struct {
		name  string
		spent bool
		hold  func(pool *RemotePool)
	}{
		{"new session", false, noHold},
		{"new session, local spent", true, noHold},
		{"hold lapsed", false, lapsed},
		{"hold lapsed, local spent", true, lapsed},
		{"pending claim", false, claimed},
		{"pending claim, local spent", true, claimed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newWarmPeerRig(t, waitsFor(relay.DefaultWait), tc.spent, func(int64) error { return realDialTimeout(t) })
			tc.hold(rig.boxA.pool)
			started := time.Now()
			resp, body, err := rig.turn(t, promptly(t), nil)
			if err != nil {
				t.Fatalf("not answered at once (%v); logs:\n%s", err, rig.logs.String())
			}
			rig.settle(t, 1)
			if resp.StatusCode != http.StatusOK || strings.Contains(body, "acct-a") || time.Since(started) > 5*time.Second {
				t.Fatalf("status = %d body = %q after %v, want another account's answer at once", resp.StatusCode, body, time.Since(started))
			}
			if rig.countLog("proxy hold started") != 0 {
				t.Fatalf("a cold session was held; logs:\n%s", rig.logs.String())
			}
		})
	}
}

// What a stranded chat's wait never changes, with the session warm on box A
// and box A refusing every dial: a side request (count_tokens), a canary
// (X-Subrouter-No-Retry) and a caller box A is not for get exactly the answer
// they get with holding off, with box A's breaker closed or open. A
// turn the hold has no room for gets a 502 (PATCHES §67;
// TestEveryHoldAnswersAtItsDeadlineWithAStatusClaudeCodeRetries).
func TestWarmWaitLeavesOtherTurnsAsTheyWere(t *testing.T) {
	for _, tc := range []struct {
		name        string
		path        string
		extra       http.Header
		maxRequests int
		breakerOpen bool
		allowFrom   string
	}{
		{"count_tokens", "/v1/messages/count_tokens", nil, 8, false, ""},
		{"count_tokens, breaker open", "/v1/messages/count_tokens", nil, 8, true, ""},
		{"canary", "/v1/messages", http.Header{subrouterNoRetryHeader: {"1"}}, 8, false, ""},
		{"box not for this caller, breaker open", "/v1/messages", nil, 8, true, "100.64.0.0/10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(holding bool) (int, string, *warmPeerRig) {
				var policy *frontWait
				if holding {
					policy = waitsFor(relay.DefaultWait)
					policy.MaxRequests = tc.maxRequests
				}
				rig := newWarmPeerRig(t, policy, false, func(int64) error { return refusedFailure() })
				if tc.breakerOpen {
					rig.boxA.pool.breaker.mu.Lock()
					rig.boxA.pool.breaker.openUntil = time.Now().Add(time.Minute)
					rig.boxA.pool.breaker.mu.Unlock()
				}
				if tc.allowFrom != "" {
					rig.boxA.pool.AllowFrom = parseAllowFrom(tc.allowFrom)
				}
				resp, body, err := rig.post(t, promptly(t), tc.path, tc.extra)
				if err != nil {
					t.Fatalf("not answered at once (%v); logs:\n%s", err, rig.logs.String())
				}
				rig.settle(t, 1)
				return resp.StatusCode, body, rig
			}
			offStatus, offBody, _ := run(false)
			status, body, rig := run(true)
			if status != offStatus || body != offBody || status != http.StatusOK {
				t.Fatalf("with the hold %d %q, without %d %q: want the same local answer", status, body, offStatus, offBody)
			}
			if rig.countLog("proxy hold started") != 0 {
				t.Fatalf("a hold started; logs:\n%s", rig.logs.String())
			}
		})
	}
}

// A new session on a spent pool whose peers cannot be dialed is held as on
// the parent change, with the warm wait on: it has nothing warm anywhere.
func TestPeersUnreachableHoldIsUnchangedByTheWarmWait(t *testing.T) {
	boxA := newContractBox(t, eligibleBoxAccount("acct-a"))
	boxB := newContractBox(t, eligibleBoxAccount("acct-b"))
	cutPeer(t, boxA.pool, peerDownFor(1, realDialTimeout(t)))
	cutPeer(t, boxB.pool, peerDownFor(1, refusedFailure()))
	rig := newHoldRig(t, holdRigOptions{
		hold:      waitsFor(relay.DefaultWait),
		upstream:  noLocalUpstream(t),
		exhausted: true,
		peers:     []*RemotePool{asOlder(boxA.pool), asOlder(boxB.pool)},
	})
	resp, body, err := rig.turn(t, promptly(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	logs := rig.logs.String()
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_box") {
		t.Fatalf("status = %d body = %q, want a box's answer; logs:\n%s", resp.StatusCode, body, logs)
	}
	if rig.countLog("proxy hold started") != 1 || !strings.Contains(logs, "reason=peers_unreachable:pool_exhausted") || strings.Contains(logs, "warm_wait") {
		t.Fatalf("want the peers_unreachable hold and no warm wait; logs:\n%s", logs)
	}
}
