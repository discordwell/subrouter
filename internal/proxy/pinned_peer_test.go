package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// PATCHES §121: a client's pin to an account this daemon does not have is
// served by the peer that holds it.

// pinPeer is a real peer daemon holding one account, in front of an upstream
// that answers each turn naming the account it was sent on. front records
// what reached the daemon.
type pinPeer struct {
	rig      *holdRig
	upstream atomic.Int64
	mu       sync.Mutex
	seen     []http.Header
	front    *httptest.Server
}

func newPinPeer(t *testing.T, account string) *pinPeer {
	t.Helper()
	p := &pinPeer{}
	// The rig counts each handler run on a buffered channel nobody reads for
	// a peer; drained until after the rig closes, so a peer asked many times
	// fails its test rather than blocking in Close.
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	p.rig = newHoldRig(t, holdRigOptions{
		upstream: func(w http.ResponseWriter, r *http.Request) {
			p.upstream.Add(1)
			_, _ = io.WriteString(w, `{"id":"msg_`+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")+`"}`)
		},
		accounts: []accounts.Account{{ID: account, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-" + account}},
	})
	go func() {
		for {
			select {
			case <-p.rig.handled:
			case <-done:
				return
			}
		}
	}()
	p.front = httptest.NewServer(p.recording(p.proxy(t)))
	t.Cleanup(p.front.Close)
	return p
}

func (p *pinPeer) proxy(t *testing.T) http.Handler {
	target, err := url.Parse(p.rig.daemon.URL)
	if err != nil {
		t.Fatal(err)
	}
	return httputil.NewSingleHostReverseProxy(target)
}

// recording notes every turn that reaches the peer; usage reads and health
// checks are not turns.
func (p *pinPeer) recording(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != remotePoolUsagePath && r.URL.Path != "/_subrouter/health" {
			p.mu.Lock()
			p.seen = append(p.seen, r.Header.Clone())
			p.mu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

func (p *pinPeer) turns() []http.Header {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]http.Header(nil), p.seen...)
}

func (p *pinPeer) pool(name string) *RemotePool {
	return NewRemotePool(p.front.URL, holdTestProxyToken, "").WithName(name)
}

// fakePeer answers every turn with one canned answer, as a daemon of another
// build would. Like any daemon, it answers its health check.
func fakePeer(t *testing.T, status int, reason, body string, count *atomic.Int64) *RemotePool {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_subrouter/health" {
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		if r.URL.Path == remotePoolUsagePath {
			http.Error(w, "admin token required", http.StatusUnauthorized)
			return
		}
		count.Add(1)
		if reason != "" {
			w.Header().Set(subrouterReasonHeader, reason)
		}
		http.Error(w, body, status)
	}))
	t.Cleanup(srv.Close)
	return NewRemotePool(srv.URL, "", "").WithName("fake")
}

func localAnswering(served *atomic.Int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		_, _ = io.WriteString(w, `{"id":"msg_local_`+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")+`"}`)
	}
}

func pinned(account string, more ...string) http.Header {
	header := http.Header{"X-Subrouter-Account": {account}}
	for i := 0; i+1 < len(more); i += 2 {
		header.Set(more[i], more[i+1])
	}
	return header
}

func TestAPinToAnAccountOnAPeerIsServedThere(t *testing.T) {
	peerA, peerB := newPinPeer(t, "acct-a"), newPinPeer(t, "acct-b")
	var local atomic.Int64
	rig := newHoldRig(t, holdRigOptions{hold: holdTestPolicy(10 * time.Second), upstream: localAnswering(&local),
		accounts: []accounts.Account{{ID: "local-1", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-local-1"}},
		peers:    []*RemotePool{peerA.pool("a"), peerB.pool("b")}})

	resp, body, err := rig.turn(t, context.Background(), pinned("acct-b"))
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_acct-b") {
		t.Fatalf("a pin to acct-b on peer b got %d %q; logs:\n%s", resp.StatusCode, body, rig.logs.String())
	}
	if got := resp.Header.Get(subrouterPeerHeader); got != "b" {
		t.Fatalf("X-Subrouter-Peer = %q, want b", got)
	}
	if len(peerA.turns()) != 1 || peerA.upstream.Load() != 0 {
		t.Fatalf("peer a saw %d turns and served %d; want it asked once and serving none", len(peerA.turns()), peerA.upstream.Load())
	}
	turns := peerB.turns()
	if len(turns) != 1 || peerB.upstream.Load() != 1 {
		t.Fatalf("peer b saw %d turns and served %d, want 1 and 1", len(turns), peerB.upstream.Load())
	}
	if got := turns[0].Get("X-Subrouter-Account"); got != "acct-b" {
		t.Fatalf("peer b got the pin %q, want acct-b", got)
	}
	if got := turns[0].Get(remotePoolTargetAccountHeader); got != "" {
		t.Fatalf("a pinned forward carried the target %q; a pin is not a target", got)
	}
	if local.Load() != 0 {
		t.Fatal("a pin to a peer's account reached this daemon's upstream")
	}
	if !strings.Contains(rig.logs.String(), `msg="remote pool does not hold the pinned account" remote=a`) {
		t.Fatalf("no line says peer a does not hold it; logs:\n%s", rig.logs.String())
	}

	// A pin to a local account is served here and asks no peer.
	resp, body, err = rig.turn(t, context.Background(), pinned("local-1"))
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_local_local-1") || len(peerA.turns())+len(peerB.turns()) != 2 {
		t.Fatalf("a pin to local-1 got %d %q, peers asked %d times in all, want served here and no peer asked", resp.StatusCode, body, len(peerA.turns())+len(peerB.turns()))
	}

	// A pin no peer holds: each is asked once, and the 503 says so.
	resp, body, err = rig.turn(t, context.Background(), pinned("nobody"))
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, `requested account "nobody" not found here or on any peer`) ||
		resp.Header.Get(subrouterReasonHeader) != pinNotHeldReason {
		t.Fatalf("a pin nobody holds got %d %q (reason %q)", resp.StatusCode, body, resp.Header.Get(subrouterReasonHeader))
	}
	if len(peerA.turns()) != 2 || len(peerB.turns()) != 2 || rig.countLog("proxy hold started") != 0 {
		t.Fatalf("a pin nobody holds asked a %d and b %d times in all and held %d times; want one more each and no hold",
			len(peerA.turns()), len(peerB.turns()), rig.countLog("proxy hold started"))
	}
}

// A peer from before §121 says it lacks the account only in its text, and is
// read that way. A peer that refuses the pinned account for any other reason
// has answered: the next peer is not asked, and the turn is not held.
func TestAPinReadsAnOlderPeerAndTakesAnyOtherAnswerAsTheAnswer(t *testing.T) {
	t.Run("an older peer's text", func(t *testing.T) {
		var asked atomic.Int64
		older := fakePeer(t, http.StatusServiceUnavailable, "account_selection", `requested account "acct-b" not found`, &asked)
		peerB := newPinPeer(t, "acct-b")
		rig := newHoldRig(t, holdRigOptions{hold: holdTestPolicy(10 * time.Second), upstream: noLocalUpstream(t), exhausted: true,
			peers: []*RemotePool{older, peerB.pool("b")}})
		resp, body, err := rig.turn(t, context.Background(), pinned("acct-b"))
		if err != nil {
			t.Fatal(err)
		}
		rig.settle(t, 1)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_acct-b") || asked.Load() != 1 {
			t.Fatalf("got %d %q with the older peer asked %d times; want b's answer after one ask", resp.StatusCode, body, asked.Load())
		}
	})
	t.Run("any other refusal", func(t *testing.T) {
		var asked atomic.Int64
		refusing := fakePeer(t, http.StatusServiceUnavailable, "account_selection", `requested account "acct-b" answers only the control plane (SUBROUTER_IDENTITY_ONLY)`, &asked)
		peerB := newPinPeer(t, "acct-b")
		rig := newHoldRig(t, holdRigOptions{hold: holdTestPolicy(10 * time.Second), upstream: noLocalUpstream(t), exhausted: true,
			peers: []*RemotePool{refusing, peerB.pool("b")}})
		resp, body, err := rig.turn(t, context.Background(), pinned("acct-b"))
		if err != nil {
			t.Fatal(err)
		}
		rig.settle(t, 1)
		if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "answers only the control plane") {
			t.Fatalf("got %d %q; want the refusing peer's own answer", resp.StatusCode, body)
		}
		if asked.Load() != 1 || len(peerB.turns()) != 0 || rig.countLog("proxy hold started") != 0 {
			t.Fatalf("refusing peer asked %d times, b %d, holds %d; want once, never, none", asked.Load(), len(peerB.turns()), rig.countLog("proxy hold started"))
		}
	})
}

// The live proof's shape: the peer that holds the pinned account is stopped
// behind an edge that never answers. The pinned turn is held, the wake
// command runs once, and the turn is served on that account once the peer
// answers, sent to it once.
func TestAPinnedTurnWaitsForAStoppedPeerAndIsServedOnceItIsWoken(t *testing.T) {
	peerB := newPinPeer(t, "acct-b")
	w := newWakeBoxServing(t, blackholing, peerB.recording(peerB.proxy(t)))
	w.pool.Token = holdTestProxyToken
	w.arm(t, w.script(t, "sleep 1\ntouch "+w.flag))
	var local atomic.Int64
	rig := newHoldRig(t, holdRigOptions{hold: holdTestPolicy(20 * time.Second), upstream: localAnswering(&local),
		accounts: []accounts.Account{{ID: "local-1", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-local-1"}},
		peers:    []*RemotePool{w.pool}})
	started := time.Now()
	resp, body, err := rig.turn(t, context.Background(), pinned("acct-b"))
	took := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	t.Logf("the pinned turn was held and served in %s", took.Round(time.Millisecond))
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_acct-b") {
		t.Fatalf("got %d %q; logs:\n%s", resp.StatusCode, body, rig.logs.String())
	}
	logs := rig.logs.String()
	if rig.countLog("proxy hold started") != 1 || !strings.Contains(logs, "reason=peers_unreachable:account_not_found") {
		t.Fatalf("want one hold naming the pinned account's peers; logs:\n%s", logs)
	}
	if w.runs() != 1 || !strings.Contains(logs, `msg="peer wake ended" remote=box exit=0`) {
		t.Fatalf("the wake command ran %d times, want once with exit 0; logs:\n%s", w.runs(), logs)
	}
	turns := peerB.turns()
	if len(turns) != 1 || turns[0].Get("X-Subrouter-Account") != "acct-b" || peerB.upstream.Load() != 1 {
		t.Fatalf("the peer saw %d turns and served %d; want the pinned turn once", len(turns), peerB.upstream.Load())
	}
	for _, line := range w.silentLines() {
		if strings.HasPrefix(line, http.MethodPost) {
			t.Fatalf("the pinned turn was sent to the stopped edge: %q", line)
		}
	}
	if local.Load() != 0 {
		t.Fatal("the pinned turn reached this daemon's upstream")
	}
}

// A pin that may not travel keeps today's answer: no peer is asked.
func TestAPinThatMayNotTravelIsNotForwarded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header http.Header
	}{
		{"X-Subrouter-No-Retry", pinned("acct-b", "X-Subrouter-No-Retry", "1")},
		{"forwarded by another daemon", pinned("acct-b", remotePoolHopHeader, "1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peerB := newPinPeer(t, "acct-b")
			rig := newHoldRig(t, holdRigOptions{hold: holdTestPolicy(10 * time.Second), upstream: noLocalUpstream(t), exhausted: true,
				peers: []*RemotePool{peerB.pool("b")}})
			resp, body, err := rig.turn(t, context.Background(), tc.header)
			if err != nil {
				t.Fatal(err)
			}
			rig.settle(t, 1)
			if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, `requested account "acct-b" not found`) ||
				strings.Contains(body, "any peer") || len(peerB.turns()) != 0 {
				t.Fatalf("got %d %q with the peer asked %d times; want today's 503 and no peer asked", resp.StatusCode, body, len(peerB.turns()))
			}
		})
	}
}

// PATCHES §124: two stopped peers, each listing its own account at its last
// usage read. A pin to the second one's account wakes it alone and is served
// there; the first, which never listed it, is sent nothing and not woken.
func TestAPinWakesOnlyThePeerThatListedTheAccount(t *testing.T) {
	peerA, peerB := newPinPeer(t, "acct-a"), newPinPeer(t, "acct-b")
	boxA := newWakeBoxServing(t, blackholing, peerA.recording(peerA.proxy(t)))
	boxB := newWakeBoxServing(t, blackholing, peerB.recording(peerB.proxy(t)))
	for _, w := range []*wakeBox{boxA, boxB} {
		w.pool.Token = holdTestProxyToken
		w.arm(t, w.script(t, "sleep 1\ntouch "+w.flag))
	}
	boxA.pool.WithName("router")
	boxB.pool.WithName("mirror")
	boxA.pool.admin.store(remotePoolUsagePath, []byte(`[{"id":"acct-a","provider":"claude"}]`), nil)
	boxB.pool.admin.store(remotePoolUsagePath, []byte(`[{"id":"acct-b","provider":"claude"}]`), nil)
	var local atomic.Int64
	rig := newHoldRig(t, holdRigOptions{hold: holdTestPolicy(20 * time.Second), upstream: localAnswering(&local),
		accounts: []accounts.Account{{ID: "local-1", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-local-1"}},
		peers:    []*RemotePool{boxA.pool, boxB.pool}})

	resp, body, err := rig.turn(t, context.Background(), pinned("acct-b"))
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_acct-b") || resp.Header.Get(subrouterPeerHeader) != "mirror" {
		t.Fatalf("got %d %q from %q; logs:\n%s", resp.StatusCode, body, resp.Header.Get(subrouterPeerHeader), rig.logs.String())
	}
	if boxB.runs() != 1 {
		t.Fatalf("mirror's wake command ran %d times, want once", boxB.runs())
	}
	if boxA.runs() != 0 || len(boxA.silentLines()) != 0 || boxA.health.Load() != 0 || len(peerA.turns()) != 0 {
		t.Fatalf("router, which never listed acct-b, was woken %d times, sent %v, checked %d times and asked %d times; want nothing",
			boxA.runs(), boxA.silentLines(), boxA.health.Load(), len(peerA.turns()))
	}
}

// A listing can be stale: the peer that listed the account says it does not
// hold it, and the rest are asked after it.
func TestAPinAsksTheRestWhenThePeerThatListedItNoLongerHoldsIt(t *testing.T) {
	peerA, peerB := newPinPeer(t, "acct-a"), newPinPeer(t, "acct-b")
	poolA, poolB := peerA.pool("a"), peerB.pool("b")
	poolA.admin.store(remotePoolUsagePath, []byte(`[{"id":"acct-b","provider":"claude"}]`), nil)
	rig := newHoldRig(t, holdRigOptions{hold: holdTestPolicy(10 * time.Second), upstream: noLocalUpstream(t), exhausted: true,
		peers: []*RemotePool{poolB, poolA}})

	resp, body, err := rig.turn(t, context.Background(), pinned("acct-b"))
	if err != nil {
		t.Fatal(err)
	}
	rig.settle(t, 1)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "msg_acct-b") {
		t.Fatalf("got %d %q; logs:\n%s", resp.StatusCode, body, rig.logs.String())
	}
	if len(peerA.turns()) != 1 || peerA.upstream.Load() != 0 || len(peerB.turns()) != 1 {
		t.Fatalf("a asked %d times (served %d), b asked %d times; want a once and serving none, then b once",
			len(peerA.turns()), peerA.upstream.Load(), len(peerB.turns()))
	}
	logs := rig.logs.String()
	if a, b := strings.Index(logs, "remote=a"), strings.Index(logs, "remote=b"); a < 0 || b < 0 || a > b {
		t.Fatalf("a, which listed acct-b, was not asked before b; logs:\n%s", logs)
	}
}
